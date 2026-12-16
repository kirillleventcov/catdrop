//go:build !js

package hop_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/hop/hoptest"
	"github.com/kirillleventcov/catdrop/internal/via"
	"github.com/kirillleventcov/catdrop/internal/via/viatest"
)

var loopback = netip.MustParseAddr("127.0.0.1")

// echoServer echoes every connection back and records where each came from.
type echoServer struct {
	addr string

	mu    sync.Mutex
	peers []string
}

func startEcho(t *testing.T) *echoServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	e := &echoServer{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			e.mu.Lock()
			e.peers = append(e.peers, c.RemoteAddr().String())
			e.mu.Unlock()
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return e
}

func (e *echoServer) from() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.peers...)
}

// named returns addr with its IP replaced by name.
func named(t *testing.T, name, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort(name, port)
}

func roundTrip(t *testing.T, c net.Conn, msg string) {
	t.Helper()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len(msg))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != msg {
		t.Fatalf("echoed %q, %v", b, err)
	}
}

// TestChain sends a connection through two hops, each of which can resolve
// only the next name, and checks that each saw only its neighbours.
func TestChain(t *testing.T) {
	ca := hoptest.NewCA(t)
	echo := startEcho(t)
	target := named(t, "echo.test", echo.addr)
	h2 := hoptest.Start(t, ca, "h2.test", target, loopback)
	h1 := hoptest.Start(t, ca, "h1.test", h2.Target, loopback)
	rec := &hoptest.Recorder{Dial: hoptest.Resolving(map[string]netip.Addr{"h1.test": loopback})}
	chain := &hop.Chain{Hops: []string{h1.Target, h2.Target}, Dial: rec.DialContext, RootCAs: ca.Pool()}

	c, err := chain.DialContext(context.Background(), "tcp", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "ping")
	c.Close()

	h1.CheckNeighbours(t, rec.Locals(), h2.Target, h2.Addr)
	h2.CheckNeighbours(t, h1.Locals(), target, echo.addr)
	if from := echo.from(); len(from) != 1 || !h2.Locals()[from[0]] {
		t.Errorf("the target was reached from %q, not from the last hop (%v)", from, h2.Locals())
	}
}

// TestChainThroughSOCKS is --via with --hops: the proxy reaches the first
// hop, and resolves its name, so the first hop sees the proxy.
func TestChainThroughSOCKS(t *testing.T) {
	ca := hoptest.NewCA(t)
	echo := startEcho(t)
	target := named(t, "echo.test", echo.addr)
	h2 := hoptest.Start(t, ca, "h2.test", target, loopback)
	h1 := hoptest.Start(t, ca, "h1.test", h2.Target, loopback)
	socks := viatest.NewSOCKS5(t, map[string]netip.Addr{"h1.test": loopback})
	p, err := via.Parse(socks.URL())
	if err != nil {
		t.Fatal(err)
	}
	chain := &hop.Chain{Hops: []string{h1.Target, h2.Target}, Dial: p.DialContext, RootCAs: ca.Pool()}
	c, err := chain.DialContext(context.Background(), "tcp", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "ping")
	c.Close()

	if got := socks.Resolved(); len(got) != 1 || got[0] != "h1.test" {
		t.Errorf("the proxy resolved %q, want just h1.test", got)
	}
	for _, e := range h1.Events() {
		if !socks.Made(e.From) {
			t.Errorf("the first hop was reached from %s, not by the proxy", e.From)
		}
	}
	h2.CheckNeighbours(t, h1.Locals(), target, echo.addr)
}

// tee records everything that crosses a connection, in both directions.
type tee struct {
	net.Conn
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (c tee) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	c.buf.Write(p[:n])
	c.mu.Unlock()
	return n, err
}

func (c tee) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.buf.Write(p)
	c.mu.Unlock()
	return c.Conn.Write(p)
}

// startSeeingHop runs a hop that records everything it forwards onward and
// back, which is everything it can read of what passes through it.
func startSeeingHop(t *testing.T, ca *hoptest.CA, name, next string) (target string, seen func() []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var buf bytes.Buffer
	host, _, _ := net.SplitHostPort(next)
	resolve := hoptest.Resolving(map[string]netip.Addr{host: loopback})
	s := &hop.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{ca.Leaf(t, name)}},
		Allow:     []string{next},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := resolve(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return tee{Conn: c, mu: &mu, buf: &buf}, nil
		},
	}
	go s.Serve(ln)
	return named(t, name, ln.Addr().String()), func() []byte {
		mu.Lock()
		defer mu.Unlock()
		return bytes.Clone(buf.Bytes())
	}
}

// TestNestedTLS checks that the first hop cannot read where a connection
// finally goes or what it carries, since both travel inside the TLS layer
// to the second hop. The second hop, which the test target does not wrap in
// TLS of its own, reads both: that is the control.
func TestNestedTLS(t *testing.T) {
	ca := hoptest.NewCA(t)
	echo := startEcho(t)
	target := named(t, "echo.test", echo.addr)
	h2, seen2 := startSeeingHop(t, ca, "h2.test", target)
	h1, seen1 := startSeeingHop(t, ca, "h1.test", h2)
	chain := &hop.Chain{
		Hops:    []string{h1, h2},
		Dial:    hoptest.Resolving(map[string]netip.Addr{"h1.test": loopback}),
		RootCAs: ca.Pool(),
	}
	c, err := chain.DialContext(context.Background(), "tcp", target)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "a payload only the target may read"
	roundTrip(t, c, secret)
	c.Close()

	for _, s := range []string{"echo.test", secret} {
		if bytes.Contains(seen1(), []byte(s)) {
			t.Errorf("the first hop read %q", s)
		}
	}
	if !bytes.Contains(seen2(), []byte(secret)) {
		t.Errorf("the last hop did not read %q, so the check cannot see anything", secret)
	}
	if !bytes.Contains(seen1(), []byte("h2.test")) {
		t.Error("the first hop did not see the second hop's name in the TLS handshake it forwarded, so the check cannot see anything")
	}
}

func TestHopRefuses(t *testing.T) {
	ca := hoptest.NewCA(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var dialed []string
	var events []hop.Event
	s := &hop.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{ca.Leaf(t, "h.test")}},
		Allow:     []string{"ok.test:1234"},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			c, s := net.Pipe()
			go func() { io.Copy(s, s); s.Close() }()
			return c, nil
		},
		Log: func(e hop.Event) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		},
	}
	go s.Serve(ln)
	h := named(t, "h.test", ln.Addr().String())
	chain := &hop.Chain{
		Hops:    []string{h},
		Dial:    hoptest.Resolving(map[string]netip.Addr{"h.test": loopback}),
		RootCAs: ca.Pool(),
	}

	for _, target := range []string{"other.test:1234", "ok.test:1235", "ok.test:443", "ok.test.evil.test:1234"} {
		_, err := chain.DialContext(context.Background(), "tcp", target)
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("%s: got %v, want a refusal", target, err)
		}
	}
	c, err := chain.DialContext(context.Background(), "tcp", "OK.Test.:1234")
	if err != nil {
		t.Fatalf("a listed target, spelled differently: %v", err)
	}
	roundTrip(t, c, "ping")
	c.Close()

	tc, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{ServerName: "h.test", RootCAs: ca.Pool()})
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(tc, "GET http://ok.test:1234/ HTTP/1.1\r\nHost: ok.test:1234\r\n\r\n")
	if b, _ := io.ReadAll(tc); !strings.HasPrefix(string(b), "HTTP/1.1 405 ") {
		t.Errorf("a GET got %q, want a 405", b)
	}
	tc.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "ok.test:1234" {
		t.Errorf("the hop dialed %q, want just ok.test:1234", dialed)
	}
	var refused int
	for _, e := range events {
		if errors.Is(e.Err, hop.ErrNotAllowed) {
			refused++
		}
	}
	if refused != 4 {
		t.Errorf("the hop logged %d refusals, want 4: %v", refused, events)
	}
}

func TestChainVerifiesHops(t *testing.T) {
	ca := hoptest.NewCA(t)
	echo := startEcho(t)
	h := hoptest.Start(t, ca, "h.test", named(t, "echo.test", echo.addr), loopback)
	resolve := hoptest.Resolving(map[string]netip.Addr{"h.test": loopback, "other.test": loopback})

	// Trusting the system's roots instead of the test CA.
	chain := &hop.Chain{Hops: []string{h.Target}, Dial: resolve}
	// Which x509 error says so depends on who verifies: Go's own verifier
	// reports an unknown authority, macOS's reports an untrusted certificate.
	// Either way the handshake fails verification.
	var verr *tls.CertificateVerificationError
	if _, err := chain.DialContext(context.Background(), "tcp", named(t, "echo.test", echo.addr)); !errors.As(err, &verr) {
		t.Errorf("a hop with an unknown CA: got %v", err)
	}
	// Reaching the hop under a name its certificate does not carry.
	chain = &hop.Chain{Hops: []string{named(t, "other.test", h.Addr)}, Dial: resolve, RootCAs: ca.Pool()}
	var herr x509.HostnameError
	if _, err := chain.DialContext(context.Background(), "tcp", named(t, "echo.test", echo.addr)); !errors.As(err, &herr) {
		t.Errorf("a hop under the wrong name: got %v", err)
	}
	for _, e := range h.Events() {
		if e.Target != "" {
			t.Errorf("an unverified hop was asked to extend: %v", e)
		}
	}
}

// TestChainHonoursContext checks that a hop that never answers cannot hold
// a dial past its context.
func TestChainHonoursContext(t *testing.T) {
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
			t.Cleanup(func() { c.Close() })
		}
	}()
	chain := &hop.Chain{Hops: []string{ln.Addr().String()}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = chain.DialContext(ctx, "tcp", "relay.test:443")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want the context's deadline", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the dial took %v", d)
	}
}

// TestBrokerThroughHops checks that the broker client catdrop builds from a
// chain reaches the broker through it, with the last hop resolving its name.
func TestBrokerThroughHops(t *testing.T) {
	ca := hoptest.NewCA(t)
	var remote string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote = r.RemoteAddr
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	su, _ := url.Parse(srv.URL)
	broker := named(t, "broker.test", su.Host)
	h2 := hoptest.Start(t, ca, "h2.test", broker, loopback)
	h1 := hoptest.Start(t, ca, "h1.test", h2.Target, loopback)
	chain := &hop.Chain{
		Hops:    []string{h1.Target, h2.Target},
		Dial:    hoptest.Resolving(map[string]netip.Addr{"h1.test": loopback}),
		RootCAs: ca.Pool(),
	}

	hc := via.HTTPClient(chain.DialContext)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	// httptest's certificate names example.com.
	hc.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	resp, err := hc.Get("https://" + broker + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "ok" {
		t.Fatalf("got %q from the broker", b)
	}
	if !h2.Locals()[remote] {
		t.Errorf("the broker was reached from %s, not from the last hop (%v)", remote, h2.Locals())
	}
}

func TestParseList(t *testing.T) {
	for in, want := range map[string]string{
		"a.example,b.example":           "a.example:443 b.example:443",
		" A.Example.:8443 , b.example ": "a.example:8443 b.example:443",
		"192.0.2.1,[2001:db8::1]:9":     "192.0.2.1:443 [2001:db8::1]:9",
		"2001:db8::1":                   "[2001:db8::1]:443",
	} {
		got, err := hop.ParseList(in)
		if err != nil {
			t.Errorf("ParseList(%q): %v", in, err)
			continue
		}
		if strings.Join(got, " ") != want {
			t.Errorf("ParseList(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"", " , ", "a.example:0", "a.example:65536", "a.example:x", ":443",
		"https://a.example", "user@a.example", "a.example/path", "a.example:443:1"} {
		if got, err := hop.ParseList(in); err == nil {
			t.Errorf("ParseList(%q) = %q, want an error", in, got)
		}
	}
	for _, port := range []int{1, 65535} {
		if _, err := hop.ParseList("a.example:" + strconv.Itoa(port)); err != nil {
			t.Errorf("port %d: %v", port, err)
		}
	}
}
