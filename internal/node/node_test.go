package node_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/invite"
	"github.com/kirillleventcov/catdrop/internal/node"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"tailscale.com/derp"
	"tailscale.com/tailcfg"
)

// testLogf logs to t until the test ends, and drops what comes after: a
// node's connection goroutines can outlive the test by a moment.
func testLogf(t *testing.T) func(string, ...any) {
	var mu sync.Mutex
	done := false
	t.Cleanup(func() {
		mu.Lock()
		done = true
		mu.Unlock()
	})
	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if !done {
			t.Logf(format, args...)
		}
	}
}

// devConfig is a dev node on free loopback ports, in dir.
func devConfig(t *testing.T, dir string) node.Config {
	return node.Config{
		Dev:        true,
		DataDir:    dir,
		Listen:     "127.0.0.1:0",
		STUNListen: "127.0.0.1:0",
		HopListen:  "127.0.0.1:0",
		Name:       "test node",
		Operator:   "the tests",
		Logf:       testLogf(t),
	}
}

func start(t *testing.T, cfg node.Config) *node.Node {
	t.Helper()
	n, err := node.Start(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { n.Close() })
	return n
}

func startDev(t *testing.T) *node.Node {
	t.Helper()
	return start(t, devConfig(t, t.TempDir()))
}

// devRoots trusts n's dev certificate, as a client told to would.
func devRoots(t *testing.T, n *node.Node) *x509.CertPool {
	t.Helper()
	b, err := os.ReadFile(n.DevCertFile())
	if err != nil {
		t.Fatal(err)
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(b) {
		t.Fatal("no certificate in the dev certificate file")
	}
	return p
}

func client(roots *x509.CertPool) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots},
			// So Accept-Encoding is exactly what a test sets, and bodies
			// arrive as the server sent them.
			DisableCompression: true,
		},
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func base(n *node.Node) string { return "https://" + n.Addr().String() }

func fetch(t *testing.T, c *http.Client, method, url string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

// TestTunnelThroughRelay brings up a real tailcat tunnel pinned to the
// node's relay, as catdrop would with --relay-region, and
// echoes bytes over it. The token names the relay and nothing else, so the
// two ends can only have met there.
func TestTunnelThroughRelay(t *testing.T) {
	n := startDev(t)

	id, err := transport.NewIdentityFromRegionJSON(n.RegionJSON())
	if err != nil {
		t.Fatal(err)
	}
	lis, err := transport.Listen(transport.ListenOptions{Identity: id, Port: 8080, Logf: testLogf(t)})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { lis.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	go func() {
		for {
			c, err := lis.Accept(ctx)
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()

	cl, err := transport.NewClient(transport.ClientOptions{Token: lis.Token(), Logf: testLogf(t)})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cl.Close()
	conn, err := cl.Dial(ctx, 8080)
	if err != nil {
		t.Fatalf("Dial through the node's relay: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	msg := []byte("through the catnode relay")
	if _, err := conn.Write(msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != string(msg) {
		t.Fatalf("echoed %q, %v", got, err)
	}
}

// TestBrokerRoundTrip runs internal/invite's broker client, the one catdrop send
// and catdrop use, against the node.
func TestBrokerRoundTrip(t *testing.T) {
	n := startDev(t)
	b := &invite.Broker{BaseURL: base(n), HTTPClient: client(devRoots(t, n))}
	ctx := context.Background()

	sealed := []byte("a sealed invitation the broker cannot open")
	put, err := b.Put(ctx, sealed, time.Hour, 1)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, left, err := b.Get(ctx, put.ID)
	if err != nil || string(got) != string(sealed) || left != 0 {
		t.Fatalf("Get: %q, %d left, %v", got, left, err)
	}
	if _, _, err := b.Get(ctx, put.ID); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Errorf("second Get: %v, want the invitation gone", err)
	}

	put, err = b.Put(ctx, sealed, time.Hour, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Delete(ctx, put.ID, put.DeleteToken); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := b.Get(ctx, put.ID); err == nil {
		t.Error("Get after Delete succeeded")
	}

	// The same origin answers the preflight a browser sends.
	resp, _ := fetch(t, client(devRoots(t, n)), http.MethodOptions, base(n)+"/api/i", nil)
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestNoBroker(t *testing.T) {
	cfg := devConfig(t, t.TempDir())
	cfg.DisableBroker = true
	n := start(t, cfg)
	b := &invite.Broker{BaseURL: base(n), HTTPClient: client(devRoots(t, n))}
	if _, err := b.Put(context.Background(), []byte("x"), time.Hour, 1); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("Put to a node without a broker: %v", err)
	}
	if e := n.Entry(); e.Broker != "" {
		t.Errorf("the entry offers a broker: %q", e.Broker)
	}
}

// echo is a TCP echo server.
func echo(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

func echoOnce(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len(msg))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != msg {
		t.Fatalf("echoed %q, %v", b, err)
	}
}

func isRefusal(err error) bool { return err != nil && strings.Contains(err.Error(), "403") }

// TestHop reaches the node's own relay and broker through its hop, which
// always lists them, and checks SetHopAllow governs everything else.
func TestHop(t *testing.T) {
	n := startDev(t)
	roots := devRoots(t, n)
	chain := &hop.Chain{Hops: []string{n.HopAddr().String()}, RootCAs: roots}
	ctx := context.Background()

	// The node itself, through its hop: TLS to the node inside TLS to the
	// hop, as a client reaching the broker over --hops does.
	hc := client(roots)
	hc.Transport.(*http.Transport).DialContext = chain.DialContext
	resp, _ := fetch(t, hc, http.MethodGet, base(n)+"/generate_204", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("the node through its own hop: %d", resp.StatusCode)
	}

	target := echo(t)
	if _, err := chain.DialContext(ctx, "tcp", target); !isRefusal(err) {
		t.Fatalf("an unlisted target: got %v, want a refusal", err)
	}
	if err := n.SetHopAllow([]string{target}); err != nil {
		t.Fatal(err)
	}
	c, err := chain.DialContext(ctx, "tcp", target)
	if err != nil {
		t.Fatalf("a target added by SetHopAllow: %v", err)
	}
	echoOnce(t, c, "through the hop")
	if got := n.HopAllow(); !slices.Equal(got, []string{target}) {
		t.Errorf("HopAllow() = %q", got)
	}

	if err := n.SetHopAllow([]string{"https://bad.example"}); err == nil {
		t.Error("SetHopAllow took a URL")
	}
	// A rejected list leaves the old one in force.
	c, err = chain.DialContext(ctx, "tcp", target)
	if err != nil {
		t.Fatalf("after a rejected SetHopAllow: %v", err)
	}
	echoOnce(t, c, "still listed")

	if err := n.SetHopAllow(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := chain.DialContext(ctx, "tcp", target); !isRefusal(err) {
		t.Errorf("a target removed by SetHopAllow: got %v, want a refusal", err)
	}
	resp, _ = fetch(t, hc, http.MethodGet, base(n)+"/derp/probe", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("the node itself after emptying the list: %d", resp.StatusCode)
	}

	// The hop presents the node's certificate and nothing a client would
	// accept for another name.
	bad := &hop.Chain{Hops: []string{"localhost:" + portOf(n.HopAddr())}, RootCAs: roots}
	var herr x509.HostnameError
	if _, err := bad.DialContext(ctx, "tcp", target); !errors.As(err, &herr) {
		t.Errorf("the hop under another name: %v", err)
	}
}

func portOf(a net.Addr) string {
	_, p, _ := net.SplitHostPort(a.String())
	return p
}

func TestNoHop(t *testing.T) {
	cfg := devConfig(t, t.TempDir())
	cfg.HopListen = ""
	n := start(t, cfg)
	if n.HopAddr() != nil || n.Entry().Hop != "" {
		t.Errorf("a hop without HopListen: %v %q", n.HopAddr(), n.Entry().Hop)
	}
	if err := n.SetHopAllow([]string{"a.example"}); err == nil {
		t.Error("SetHopAllow without a hop succeeded")
	}
	cfg.HopAllow = []string{"a.example"}
	cfg.DataDir = t.TempDir()
	if _, err := node.Start(context.Background(), cfg); err == nil {
		t.Error("HopAllow without HopListen was accepted")
	}
}

// TestWebSocketDERP upgrades /derp the way the browser client does, and
// reads the relay's first frame over the WebSocket.
func TestWebSocketDERP(t *testing.T) {
	n := startDev(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, "wss://"+n.Addr().String()+"/derp", &websocket.DialOptions{
		HTTPClient:   client(devRoots(t, n)),
		Subprotocols: []string{"derp"},
	})
	if err != nil {
		t.Fatalf("WebSocket upgrade: %v", err)
	}
	defer c.CloseNow()
	if resp.StatusCode != http.StatusSwitchingProtocols || c.Subprotocol() != "derp" {
		t.Fatalf("upgrade: %d, subprotocol %q", resp.StatusCode, c.Subprotocol())
	}
	typ, msg, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The server key frame: type, length, magic, then the relay's key.
	want := n.RelayKey().Raw32()
	if typ != websocket.MessageBinary || len(msg) < derp.FrameHeaderLen+len(derp.Magic)+derp.KeyLen ||
		derp.FrameType(msg[0]) != derp.FrameServerKey ||
		string(msg[derp.FrameHeaderLen:][:len(derp.Magic)]) != derp.Magic ||
		string(msg[derp.FrameHeaderLen+len(derp.Magic):][:derp.KeyLen]) != string(want[:]) {
		t.Fatalf("first frame %x, want the server key %x", msg, want)
	}

	// Without an upgrade, /derp says what it needs.
	r, _ := fetch(t, client(devRoots(t, n)), http.MethodGet, base(n)+"/derp", nil)
	if r.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("GET /derp: %d", r.StatusCode)
	}
}

// TestHTTP1Only checks the HTTPS listener never negotiates HTTP/2, which
// would leave the relay and the WebSocket upgrade nothing to take over.
func TestHTTP1Only(t *testing.T) {
	n := startDev(t)
	c, err := tls.Dial("tcp", n.Addr().String(), &tls.Config{RootCAs: devRoots(t, n), NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if p := c.ConnectionState().NegotiatedProtocol; p != "http/1.1" {
		t.Errorf("negotiated %q", p)
	}
	// And the relay's meta certificate follows the dev certificate, as
	// derper sends it.
	if certs := c.ConnectionState().PeerCertificates; len(certs) != 2 || !strings.HasPrefix(certs[1].Subject.CommonName, "derpkey") {
		t.Errorf("%d certificates; the second is %v", len(certs), certs[len(certs)-1].Subject)
	}
}

func TestProbes(t *testing.T) {
	cfg := devConfig(t, t.TempDir())
	cfg.HTTPListen = "127.0.0.1:0"
	n := start(t, cfg)
	c := client(devRoots(t, n))
	for _, p := range []string{"/derp/probe", "/derp/latency-check"} {
		if r, _ := fetch(t, c, http.MethodGet, base(n)+p, nil); r.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", p, r.StatusCode)
		}
	}
	r, _ := fetch(t, c, http.MethodGet, base(n)+"/generate_204", map[string]string{"X-Tailscale-Challenge": "abc"})
	if r.StatusCode != http.StatusNoContent || r.Header.Get("X-Tailscale-Response") != "response abc" {
		t.Errorf("/generate_204: %d %v", r.StatusCode, r.Header)
	}

	// Plain HTTP: the captive-portal check, and a redirect for the rest
	// to the node's own name, whatever Host the request named.
	plain := "http://" + n.HTTPAddr().String()
	if r, _ := fetch(t, c, http.MethodGet, plain+"/generate_204", nil); r.StatusCode != http.StatusNoContent {
		t.Errorf("plain /generate_204: %d", r.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, plain+"/i/abc?x=1", nil)
	req.Host = "evil.example"
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusMovedPermanently || loc != base(n)+"/i/abc?x=1" {
		t.Errorf("plain GET: %d to %q", resp.StatusCode, loc)
	}
}

// TestAbout checks / without a web app, and robots.txt.
func TestAbout(t *testing.T) {
	n := startDev(t)
	c := client(devRoots(t, n))
	r, body := fetch(t, c, http.MethodGet, base(n)+"/", nil)
	if r.StatusCode != http.StatusOK || !strings.Contains(body, "catnode") || !strings.Contains(body, "the tests") {
		t.Errorf("/: %d %q", r.StatusCode, body)
	}
	if r, _ := fetch(t, c, http.MethodGet, base(n)+"/index.html", nil); r.StatusCode != http.StatusNotFound {
		t.Errorf("/index.html without a web app: %d", r.StatusCode)
	}
	if _, body := fetch(t, c, http.MethodGet, base(n)+"/robots.txt", nil); body != "User-agent: *\nDisallow: /\n" {
		t.Errorf("robots.txt: %q", body)
	}
}

// webDir builds a web directory like web/public after a build, plus things
// that must not be served, and a secret outside it.
func webDir(t *testing.T) (dir, secret string) {
	t.Helper()
	top := t.TempDir()
	dir = filepath.Join(top, "public")
	secret = "the secret outside the web directory"
	files := map[string]string{
		"index.html":    "<!doctype html><title>catdrop</title>",
		"main.js":       "console.log('app')",
		"styles.css":    "body{}",
		"wasm_exec.js":  "// go",
		"main.wasm":     "RAW-WASM",
		"main.wasm.gz":  "GZ-WASM",
		"main.wasm.zst": "ZST-WASM",
		"main.js.map":   "{}",
		".assetsignore": "main.wasm",
		"sub/x.txt":     "in a subdirectory",
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(top, "secret.txt"), []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(top, "secret.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(top, filepath.Join(dir, "up")); err != nil {
		t.Fatal(err)
	}
	return dir, secret
}

const wantCSP = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self'; " +
	"connect-src 'self' https: wss:; img-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'"

func TestWebApp(t *testing.T) {
	dir, secret := webDir(t)
	cfg := devConfig(t, t.TempDir())
	cfg.WebDir = dir
	n := start(t, cfg)
	c := client(devRoots(t, n))

	for _, p := range []string{"/", "/i/xK3nQ2vB7pLm_-9"} {
		r, body := fetch(t, c, http.MethodGet, base(n)+p, nil)
		if r.StatusCode != http.StatusOK || !strings.Contains(body, "<title>catdrop") {
			t.Errorf("%s: %d %q", p, r.StatusCode, body)
		}
		for k, v := range map[string]string{
			"Content-Security-Policy": wantCSP,
			"Referrer-Policy":         "no-referrer",
			"X-Content-Type-Options":  "nosniff",
			"X-Frame-Options":         "DENY",
			"Content-Type":            "text/html; charset=utf-8",
		} {
			if got := r.Header.Get(k); got != v {
				t.Errorf("%s: %s is %q, want %q", p, k, got, v)
			}
		}
	}
	for p, ctype := range map[string]string{"/main.js": "text/javascript", "/styles.css": "text/css", "/wasm_exec.js": "text/javascript", "/sub/x.txt": "text/plain"} {
		r, _ := fetch(t, c, http.MethodGet, base(n)+p, nil)
		if r.StatusCode != http.StatusOK || !strings.HasPrefix(r.Header.Get("Content-Type"), ctype) || r.Header.Get("Content-Security-Policy") != wantCSP {
			t.Errorf("%s: %d %q", p, r.StatusCode, r.Header.Get("Content-Type"))
		}
	}

	// The wasm binary, in the best encoding offered.
	for _, tc := range []struct{ accept, body, encoding string }{
		{"gzip, deflate, br, zstd", "ZST-WASM", "zstd"},
		{"gzip", "GZ-WASM", "gzip"},
		{"", "RAW-WASM", ""},
		{"identity", "RAW-WASM", ""},
		{"zstd;q=0, gzip;q=0", "RAW-WASM", ""},
		{"zstd;q=0, gzip", "GZ-WASM", "gzip"},
	} {
		hdr := map[string]string{}
		if tc.accept != "" {
			hdr["Accept-Encoding"] = tc.accept
		}
		r, body := fetch(t, c, http.MethodGet, base(n)+"/main.wasm?v=0123abcd", hdr)
		if r.StatusCode != http.StatusOK || body != tc.body || r.Header.Get("Content-Encoding") != tc.encoding {
			t.Errorf("Accept-Encoding %q: %d %q encoded %q", tc.accept, r.StatusCode, body, r.Header.Get("Content-Encoding"))
		}
		for k, v := range map[string]string{
			"Content-Type":  "application/wasm",
			"Cache-Control": "public, max-age=31536000, immutable",
			"Vary":          "Accept-Encoding",
		} {
			if got := r.Header.Get(k); got != v {
				t.Errorf("Accept-Encoding %q: %s is %q", tc.accept, k, got)
			}
		}
	}
	// Without the build's hash the address outlives the build, so it has to
	// be checked again, which its ETag makes cheap.
	r, _ := fetch(t, c, http.MethodGet, base(n)+"/main.wasm", nil)
	if got := r.Header.Get("Cache-Control"); got != "public, no-cache" {
		t.Errorf("/main.wasm without a hash: Cache-Control is %q", got)
	}
	if r, _ := fetch(t, c, http.MethodGet, base(n)+"/main.wasm", map[string]string{"If-None-Match": r.Header.Get("ETag")}); r.StatusCode != http.StatusNotModified {
		t.Errorf("/main.wasm again with its ETag: %d", r.StatusCode)
	}
	// A variant missing from the directory falls through to the next.
	os.Remove(filepath.Join(dir, "main.wasm.zst"))
	if r, body := fetch(t, c, http.MethodGet, base(n)+"/main.wasm", map[string]string{"Accept-Encoding": "zstd, gzip"}); body != "GZ-WASM" || r.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("without the .zst: %q %q", body, r.Header.Get("Content-Encoding"))
	}

	// Nothing else: no variant by name, no hidden or build-only file, no
	// directory or listing, and nothing outside the directory.
	for _, p := range []string{
		"/main.wasm.gz", "/main.js.map", "/.assetsignore", "/sub", "/sub/", "/up/secret.txt",
		"/link.txt", "/i/", "/i/a/b", "/nope.js", "/up",
	} {
		r, body := fetch(t, c, http.MethodGet, base(n)+p, nil)
		if r.StatusCode != http.StatusNotFound || strings.Contains(body, secret) {
			t.Errorf("%s: %d %q, want a 404", p, r.StatusCode, body)
		}
	}
	if r, _ := fetch(t, c, http.MethodPost, base(n)+"/", nil); r.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /: %d", r.StatusCode)
	}

	// Traversal, sent raw so no client cleans the path first.
	for _, p := range []string{"/../secret.txt", "/%2e%2e/secret.txt", "/..%2fsecret.txt", "/sub/../../secret.txt", "/./../secret.txt"} {
		status, body := rawGet(t, n, p)
		if status == http.StatusOK || strings.Contains(body, secret) {
			t.Errorf("GET %s: %d %q", p, status, body)
		}
	}
}

// rawGet sends a GET for path exactly as given.
func rawGet(t *testing.T, n *node.Node, path string) (int, string) {
	t.Helper()
	c, err := tls.Dial("tcp", n.Addr().String(), &tls.Config{RootCAs: devRoots(t, n)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestWebDirWithoutIndex(t *testing.T) {
	cfg := devConfig(t, t.TempDir())
	cfg.WebDir = t.TempDir()
	if _, err := node.Start(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "index.html") {
		t.Errorf("a web directory without index.html: %v", err)
	}
}

// TestPersistence restarts a node on the same data directory: the relay key
// and the dev certificate survive, so a region file written before still
// pins the right certificate.
func TestPersistence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state") // created by the node
	cfg := devConfig(t, dir)
	n1, err := node.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	key1, region1 := n1.RelayKey(), regionOf(t, n1.RegionJSON())
	n1.Close()
	select {
	case <-n1.Done():
	default:
		t.Error("Done is open after Close")
	}

	fi, err := os.Stat(filepath.Join(dir, "relay.key"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("relay.key has mode %v", fi.Mode().Perm())
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the data directory: %v %v", fi.Mode().Perm(), err)
	}

	n2 := start(t, cfg)
	if n2.RelayKey() != key1 {
		t.Errorf("the relay key changed across a restart: %v, then %v", key1, n2.RelayKey())
	}
	if got := regionOf(t, n2.RegionJSON()).Nodes[0].CertName; got != region1.Nodes[0].CertName {
		t.Errorf("the dev certificate changed across a restart: %s, then %s", region1.Nodes[0].CertName, got)
	}

	// A different directory is a different relay.
	other := start(t, devConfig(t, t.TempDir()))
	if other.RelayKey() == key1 {
		t.Error("two data directories gave one relay key")
	}
}

func regionOf(t *testing.T, b []byte) *tailcfg.DERPRegion {
	t.Helper()
	var r tailcfg.DERPRegion
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Nodes) != 1 {
		t.Fatalf("%d nodes in %s", len(r.Nodes), b)
	}
	return &r
}

// TestRegionAndEntry checks what a client pins and what a registry lists.
func TestRegionAndEntry(t *testing.T) {
	n := startDev(t)
	reg := regionOf(t, n.RegionJSON())
	dn := reg.Nodes[0]
	certPEM, _ := os.ReadFile(n.DevCertFile())
	blk, _ := pem.Decode(certPEM)
	sum := sha256.Sum256(blk.Bytes)
	if dn.CertName != "sha256-raw:"+hex.EncodeToString(sum[:]) {
		t.Errorf("CertName %q does not pin the dev certificate", dn.CertName)
	}
	if dn.HostName != "127.0.0.1" || dn.DERPPort != n.Addr().(*net.TCPAddr).Port ||
		dn.STUNPort != n.STUNAddr().(*net.UDPAddr).Port || reg.RegionID != dn.RegionID || dn.InsecureForTests {
		t.Errorf("region %s", n.RegionJSON())
	}
	onDisk, err := os.ReadFile(n.RegionFile())
	if err != nil || strings.TrimSpace(string(onDisk)) != string(n.RegionJSON()) {
		t.Errorf("region.json holds %q (%v), want %s", onDisk, err, n.RegionJSON())
	}

	e := n.Entry()
	hostPort := n.Addr().String()
	want := node.Entry{
		Name:     "test node",
		Operator: "the tests",
		Relay:    hostPort,
		STUNPort: n.STUNAddr().(*net.UDPAddr).Port,
		Hop:      n.HopAddr().String(),
		Broker:   "https://" + hostPort,
	}
	if e != want {
		t.Errorf("Entry() = %+v, want %+v", e, want)
	}

	// The JSON has exactly the registry's fields.
	for _, tc := range []struct {
		e    node.Entry
		want string
	}{
		{node.Entry{Name: "n", Operator: "o", Country: "DE", Relay: "r.example", STUNPort: -1, Hop: "r.example:8443", Broker: "https://r.example"},
			`{"name":"n","operator":"o","country":"DE","relay":"r.example","stun_port":-1,"hop":"r.example:8443","broker":"https://r.example"}`},
		{node.Entry{Name: "n", Relay: "r.example:444"},
			`{"name":"n","operator":"","relay":"r.example:444"}`},
	} {
		b, _ := json.Marshal(tc.e)
		if string(b) != tc.want {
			t.Errorf("%s, want %s", b, tc.want)
		}
	}

	// No STUN: the region and the entry both say so.
	cfg := devConfig(t, t.TempDir())
	cfg.STUNListen = ""
	cfg.Country = "nl"
	ns := start(t, cfg)
	if regionOf(t, ns.RegionJSON()).Nodes[0].STUNPort != -1 || ns.Entry().STUNPort != -1 || ns.Entry().Country != "NL" {
		t.Errorf("without STUN: %s %+v", ns.RegionJSON(), ns.Entry())
	}
}

func TestConfigErrors(t *testing.T) {
	ok := func() node.Config { return devConfig(t, t.TempDir()) }
	for name, mutate := range map[string]func(*node.Config){
		"no data directory":         func(c *node.Config) { c.DataDir = "" },
		"no certificate source":     func(c *node.Config) { c.Dev = false },
		"two certificate sources":   func(c *node.Config) { c.ACME = true },
		"a key without certificate": func(c *node.Config) { c.Dev = false; c.KeyFile = "k.pem" },
		"dev on every interface":    func(c *node.Config) { c.Listen = ":0" },
		"dev hop on a public IP":    func(c *node.Config) { c.HopListen = "0.0.0.0:0" },
		"dev STUN unspecified host": func(c *node.Config) { c.STUNListen = ":0" },
		"dev under another name":    func(c *node.Config) { c.Hostname = "node.example" },
		"a bad country":             func(c *node.Config) { c.Country = "Germany" },
		"a bad hop target":          func(c *node.Config) { c.HopAllow = []string{"https://x.example"} },
		"ACME for an address": func(c *node.Config) {
			c.Dev, c.ACME, c.Hostname = false, true, "192.0.2.1"
		},
		"ACME without a hostname": func(c *node.Config) { c.Dev, c.ACME = false, true },
		"a hostname with a port": func(c *node.Config) {
			c.Dev, c.ACME, c.Hostname = false, true, "node.example:443"
		},
		"a hostname with a scheme": func(c *node.Config) {
			c.Dev, c.ACME, c.Hostname = false, true, "https://node.example"
		},
	} {
		cfg := ok()
		mutate(&cfg)
		if n, err := node.Start(context.Background(), cfg); err == nil {
			n.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestStopsWithContext closes the node when its context ends.
func TestStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	n, err := node.Start(ctx, devConfig(t, t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-n.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the node outlived its context")
	}
	if err := n.Err(); err != nil {
		t.Errorf("Err after a clean stop: %v", err)
	}
	if _, err := net.DialTimeout("tcp", n.Addr().String(), time.Second); err == nil {
		t.Error("the HTTPS listener still accepts")
	}
}

// writeCert writes a certificate for host, signed by a throwaway CA, and
// returns the files and a pool trusting the CA.
func writeCert(t *testing.T, dir, host string) (certFile, keyFile string, roots *x509.CertPool) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certFile, keyFile = filepath.Join(dir, host+".crt"), filepath.Join(dir, host+".key")
	os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	roots = x509.NewCertPool()
	roots.AddCert(ca)
	return certFile, keyFile, roots
}

// TestCertFiles runs a node on a certificate from files, as an operator with
// certbot would, reached by its name.
func TestCertFiles(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, roots := writeCert(t, dir, "node.test")
	cfg := node.Config{
		Hostname: "Node.Test.",
		CertFile: certFile,
		KeyFile:  keyFile,
		DataDir:  filepath.Join(dir, "state"),
		Listen:   "127.0.0.1:0",
		Logf:     testLogf(t),
	}
	n := start(t, cfg)
	_, port, _ := net.SplitHostPort(n.Addr().String())
	if e := n.Entry(); e.Relay != "node.test:"+port || e.Broker != "https://node.test:"+port || e.Hop != "" || e.STUNPort != -1 {
		t.Errorf("entry %+v", e)
	}
	if n.DevCertFile() != "" || n.RegionFile() != "" {
		t.Error("dev files outside dev mode")
	}
	if dn := regionOf(t, n.RegionJSON()).Nodes[0]; dn.CertName != "" || dn.HostName != "node.test" {
		t.Errorf("region %s", n.RegionJSON())
	}

	hc := client(roots)
	hc.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, n.Addr().String())
	}
	b := &invite.Broker{BaseURL: "https://node.test:" + port, HTTPClient: hc}
	put, err := b.Put(context.Background(), []byte("sealed"), time.Minute, 1)
	if err != nil {
		t.Fatalf("Put by name: %v", err)
	}
	if _, _, err := b.Get(context.Background(), put.ID); err != nil {
		t.Fatalf("Get by name: %v", err)
	}

	// A certificate for another name is refused at start.
	other, otherKey, _ := writeCert(t, dir, "other.test")
	cfg.CertFile, cfg.KeyFile, cfg.DataDir = other, otherKey, t.TempDir()
	if _, err := node.Start(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "does not name") {
		t.Errorf("a certificate for another name: %v", err)
	}
}

// TestShortLinkWithoutWebApp: on a node that does not serve the browser app,
// a short link opened in a browser explains itself and runs nothing.
func TestShortLinkWithoutWebApp(t *testing.T) {
	n := start(t, devConfig(t, t.TempDir()))
	hc := client(devRoots(t, n))
	resp, err := hc.Get(base(n) + "/i/xK3nQ2vB7pLm_-9")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), "catdrop get") {
		t.Errorf("the page does not say how to open the invitation:\n%s", body)
	}
	if strings.Contains(string(body), "<script") {
		t.Error("the page carries a script")
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("Content-Security-Policy is %q", csp)
	}
	for _, p := range []string{"/i/", "/i/a/b", "/nope"} {
		resp, err := hc.Get(base(n) + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}
}
