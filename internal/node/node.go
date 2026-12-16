// Package node assembles a catnode: everything a volunteer runs on one
// machine so that catdrop users can rely on it.
//
//   - A DERP relay with STUN, wired the way Tailscale's cmd/derper wires
//     derpserver, WebSockets included, since browsers reach a relay no other
//     way. It forwards WireGuard ciphertext it cannot read.
//   - A hop (internal/hop) on its own port, with the same certificate, whose
//     list of onward targets can be replaced while it runs.
//   - The invitation broker (internal/broker) at /api/i, holding sealed
//     invitations in memory.
//   - Optionally, the browser app, served from a directory.
//
// The relay, the broker and the app share one HTTPS origin, which is what
// the protocol assumes: a link is <base>/i/<id>#<key>, and both the page and
// the CLI derive the broker's API from that <base>.
//
// Nothing here keeps an access log, and nothing that names a client's
// address is logged unless Config.Verbose is set.
package node

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kirillleventcov/catdrop/internal/broker"
	"github.com/kirillleventcov/catdrop/internal/hop"

	"golang.org/x/crypto/acme"
	"golang.org/x/time/rate"
	"tailscale.com/atomicfile"
	"tailscale.com/derp/derpserver"
	"tailscale.com/net/ktimeout"
	"tailscale.com/net/stunserver"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// Defaults.
const (
	// DefaultAcceptRate and DefaultAcceptBurst limit how fast each TCP
	// listener accepts connections, before any TLS work is spent on them.
	// derper offers the same limit and leaves it off; a volunteer's VPS is
	// better served by a ceiling. The burst absorbs a crowd of browsers
	// loading the app at once; the rate is still 180,000 an hour.
	DefaultAcceptRate  = 50
	DefaultAcceptBurst = 500

	// RegionID is the region ID in RegionJSON, the one scripts/local-relay.sh
	// uses. A client pinned to one region never compares it with another.
	RegionID = 900

	// defaultDevListen is where a dev node listens unless told otherwise,
	// the port scripts/local-relay.sh uses.
	defaultDevListen = "127.0.0.1:3340"

	// shutdownGrace bounds how long Close waits for requests in flight.
	shutdownGrace = 5 * time.Second

	// tcpKeepAlive and tcpUserTimeout are derper's: keepalives are rare to
	// save mobile batteries, DERP has its own, and a hung connection is
	// dropped within seconds (on Linux, where the user timeout exists).
	tcpKeepAlive   = 10 * time.Minute
	tcpUserTimeout = 15 * time.Second
)

// Config configures a node. Exactly one of Dev, ACME, or CertFile and
// KeyFile chooses where its certificate comes from.
type Config struct {
	// Hostname is the name clients reach the node by, and the name its
	// certificate must carry. Required, except in Dev mode, where it is
	// 127.0.0.1 and may be left empty.
	Hostname string

	// DataDir holds the node's state: the relay key, the ACME cache, and in
	// Dev mode the self-signed certificate and region.json. Required; it is
	// created with mode 0700 if missing.
	DataDir string

	// Dev runs a node for trying catdrop on one machine: a self-signed
	// certificate for 127.0.0.1, generated once and kept in DataDir, and a
	// region.json beside it pinning that certificate by hash, for
	// catdrop send --relay-region=@<DataDir>/region.json. Every listener must
	// be on a loopback address, so a dev node is never an open relay on the
	// local network.
	Dev bool

	// CertFile and KeyFile are a PEM certificate chain and key for
	// Hostname. They are reread when they change on disk, so a renewal
	// needs no restart.
	CertFile, KeyFile string

	// ACME gets a certificate for Hostname, and only Hostname, from Let's
	// Encrypt (or ACMEDirectoryURL), caching it in DataDir. It answers the
	// TLS-ALPN challenge on Listen and the HTTP challenge on HTTPListen;
	// the CA reaches them on ports 443 and 80, so at least one must be
	// reachable there.
	ACME bool
	// ACMEEmail is the ACME account's contact address. Optional.
	ACMEEmail string
	// ACMEDirectoryURL selects another CA, such as Let's Encrypt's staging
	// directory. Empty means Let's Encrypt.
	ACMEDirectoryURL string

	// Listen is the HTTPS address serving the relay, the broker and the
	// web app. Empty means ":443", or 127.0.0.1:3340 in Dev mode. Port 0
	// picks a free port; Addr reports it.
	Listen string

	// HTTPListen is the plain HTTP address, normally ":80": it answers ACME
	// HTTP challenges and the captive-portal check at /generate_204, and
	// redirects everything else to HTTPS. Empty disables it.
	HTTPListen string

	// STUNListen is the UDP address of the STUN server, normally ":3478",
	// which native clients use to learn their public address and try a
	// direct path. Empty disables it.
	STUNListen string

	// HopListen is the hop's address, normally ":8443". Empty disables the
	// hop.
	HopListen string

	// HopAllow lists, as host[:port], what the hop extends connections to
	// beyond this node itself: other hops, relays and brokers. The node's
	// own Hostname and port are always allowed, since a hop beside a relay
	// is there to reach it. SetHopAllow replaces this list while the node
	// runs.
	HopAllow []string

	// HopAllowPrivate lets the hop extend to addresses that are not public
	// (loopback, private, link-local). Dev implies it. Otherwise leave it
	// off: see hop.Server.AllowPrivate.
	HopAllowPrivate bool

	// DisableBroker turns the invitation broker off.
	DisableBroker bool

	// Broker configures the broker. Its Logf defaults to the node's.
	Broker broker.Config

	// WebDir, if set, is a directory holding the built browser app
	// (index.html, main.js, styles.css, wasm_exec.js, and main.wasm with its
	// .zst and .gz variants) to serve at /. Without it, / says what this
	// server is.
	WebDir string

	// Name, Operator and Country describe the node in its registry Entry.
	// Name defaults to Hostname. Country, if set, is an ISO 3166-1 alpha-2
	// code.
	Name, Operator, Country string

	// AcceptRate is how many new connections per second each TCP listener
	// accepts; connections beyond it are closed at once, before TLS. Zero
	// means DefaultAcceptRate; math.Inf(1) means no limit, as derper's
	// default.
	AcceptRate float64
	// AcceptBurst is the limiter's burst. Zero means DefaultAcceptBurst.
	AcceptBurst int

	// RelayClientBytesPerSec, if nonzero, limits how fast each relay client
	// may send, with RelayClientBurstBytes of burst: derper's per-client
	// rate limit. Zero, the default, leaves it off, as derper does.
	RelayClientBytesPerSec uint64
	RelayClientBurstBytes  uint64

	// Verbose logs the relay's and the hop's per-connection messages, and
	// the HTTP server's errors. These name clients' addresses.
	Verbose bool

	// Logf receives the node's log lines. Nil means the standard logger.
	Logf func(format string, args ...any)
}

// Node is a running catnode.
type Node struct {
	cfg  Config
	logf func(string, ...any)

	derp    *derpserver.Server
	broker  *broker.Broker
	hop     *hop.Server
	hopSelf string // the node itself, as the hop lists it
	web     *webApp
	certs   *certSource
	stun    *stunserver.STUNServer
	stopCtx context.CancelFunc

	mainLn, httpLn, hopLn net.Listener
	mainSrv, httpSrv      *http.Server

	regionJSON []byte
	entry      Entry

	allowMu  sync.Mutex
	hopAllow []string

	wg        sync.WaitGroup
	closing   atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
	errMu     sync.Mutex
	err       error
}

// Start starts a node. It runs until Close is called or ctx is done.
func Start(ctx context.Context, cfg Config) (_ *Node, err error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	n := &Node{cfg: cfg, logf: logf, done: make(chan struct{})}
	// Everything opened so far is closed again if a later step fails.
	var cleanup []func()
	defer func() {
		if err != nil {
			for i := len(cleanup) - 1; i >= 0; i-- {
				cleanup[i]()
			}
		}
	}()

	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("node: the data directory: %w", err)
	}
	priv, err := loadRelayKey(filepath.Join(cfg.DataDir, relayKeyFile), logf)
	if err != nil {
		return nil, err
	}
	if n.certs, err = newCertSource(&cfg, logf); err != nil {
		return nil, err
	}
	if cfg.WebDir != "" {
		if n.web, err = newWebApp(cfg.WebDir); err != nil {
			return nil, err
		}
		cleanup = append(cleanup, func() { n.web.Close() })
		if !n.web.hasWasm() {
			logf("WARNING: %s has no main.wasm; the page will load but cannot run", cfg.WebDir)
		}
	}

	n.derp = derpserver.New(priv, n.verbosef("relay: "))
	cleanup = append(cleanup, func() { n.derp.Close() })
	if cfg.RelayClientBytesPerSec > 0 {
		n.derp.UpdateRateLimits(derpserver.RateConfig{
			PerClientRateLimitBytesPerSec: cfg.RelayClientBytesPerSec,
			PerClientRateBurstBytes:       cfg.RelayClientBurstBytes,
		})
	}

	lc := net.ListenConfig{
		Control:   ktimeout.UserTimeout(tcpUserTimeout),
		KeepAlive: tcpKeepAlive,
	}
	// MPTCP does not support the user timeout set above.
	lc.SetMultipathTCP(false)
	listen := func(addr string) (net.Listener, error) {
		ln, err := lc.Listen(context.Background(), "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("node: %w", err)
		}
		cleanup = append(cleanup, func() { ln.Close() })
		limit := rate.Limit(cfg.AcceptRate)
		if math.IsInf(cfg.AcceptRate, 1) {
			limit = rate.Inf
		}
		return &limitedListener{Listener: ln, lim: rate.NewLimiter(limit, cfg.AcceptBurst)}, nil
	}
	if n.mainLn, err = listen(cfg.Listen); err != nil {
		return nil, err
	}
	if cfg.HTTPListen != "" {
		if n.httpLn, err = listen(cfg.HTTPListen); err != nil {
			return nil, err
		}
	}
	if cfg.HopListen != "" {
		if n.hopLn, err = listen(cfg.HopListen); err != nil {
			return nil, err
		}
	}
	stunCtx, stopSTUN := context.WithCancel(context.Background())
	n.stopCtx = stopSTUN
	cleanup = append(cleanup, stopSTUN)
	if cfg.STUNListen != "" {
		n.stun = stunserver.New(stunCtx)
		if err := n.stun.Listen(cfg.STUNListen); err != nil {
			return nil, fmt.Errorf("node: STUN: %w", err)
		}
	}

	mainPort := n.mainLn.Addr().(*net.TCPAddr).Port
	n.hopSelf = net.JoinHostPort(cfg.Hostname, strconv.Itoa(mainPort))
	if n.hopLn != nil {
		n.hop = &hop.Server{
			// The hop does its own TLS, and needs nothing from the main
			// listener's configuration but the certificate.
			TLSConfig: &tls.Config{GetCertificate: n.certs.get},
			Log:       n.logHop,
			// A dev node is on the loopback address, so its hop has to be
			// allowed to reach it. Anywhere else the hop refuses whatever
			// is not a public address, however it came to be listed.
			AllowPrivate: cfg.Dev || cfg.HopAllowPrivate,
			// The relay on this node is the one thing here a chain may
			// end at.
			OwnPorts: []int{mainPort},
		}
		if err := n.SetHopAllow(cfg.HopAllow); err != nil {
			return nil, err
		}
	}
	if !cfg.DisableBroker {
		bc := cfg.Broker
		if bc.Logf == nil {
			bc.Logf = logf
		}
		n.broker = broker.New(bc)
		cleanup = append(cleanup, func() { n.broker.Close() })
	}

	if err := n.describe(); err != nil {
		return nil, err
	}
	if cfg.Dev {
		if err := atomicfile.WriteFile(filepath.Join(cfg.DataDir, regionFile), append(n.RegionJSON(), '\n'), 0o600); err != nil {
			return nil, fmt.Errorf("node: writing the region file: %w", err)
		}
	}

	n.serve()
	go func() {
		select {
		case <-ctx.Done():
			n.Close()
		case <-n.done:
		}
	}()
	return n, nil
}

// normalize checks cfg and fills in its defaults.
func (cfg *Config) normalize() error {
	if cfg.DataDir == "" {
		return errors.New("node: no data directory")
	}
	modes := 0
	for _, on := range []bool{cfg.Dev, cfg.ACME, cfg.CertFile != "" || cfg.KeyFile != ""} {
		if on {
			modes++
		}
	}
	if modes != 1 {
		return errors.New("node: choose exactly one source of certificate: Dev, ACME, or CertFile and KeyFile")
	}
	if (cfg.CertFile == "") != (cfg.KeyFile == "") {
		return errors.New("node: CertFile and KeyFile go together")
	}

	cfg.Hostname = strings.ToLower(strings.TrimSuffix(cfg.Hostname, "."))
	if cfg.Dev {
		if cfg.Hostname != "" && cfg.Hostname != devHost {
			return fmt.Errorf("node: a dev node answers only to %s, not %q", devHost, cfg.Hostname)
		}
		cfg.Hostname = devHost
		if cfg.Listen == "" {
			cfg.Listen = defaultDevListen
		}
		for _, a := range []string{cfg.Listen, cfg.HTTPListen, cfg.STUNListen, cfg.HopListen} {
			if a != "" && !isLoopback(a) {
				return fmt.Errorf("node: a dev node listens on loopback addresses only, not %q", a)
			}
		}
	} else if cfg.Listen == "" {
		cfg.Listen = ":443"
	}
	if err := checkHostname(cfg.Hostname); err != nil {
		return err
	}
	if cfg.ACME {
		if _, err := netip.ParseAddr(cfg.Hostname); err == nil {
			return fmt.Errorf("node: ACME needs a DNS name, not the address %s", cfg.Hostname)
		}
	}
	if cfg.Country != "" {
		c := strings.ToUpper(cfg.Country)
		if len(c) != 2 || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z' {
			return fmt.Errorf("node: country %q is not a two-letter ISO 3166 code", cfg.Country)
		}
		cfg.Country = c
	}
	if len(cfg.HopAllow) > 0 && cfg.HopListen == "" {
		return errors.New("node: HopAllow lists targets for a hop, but HopListen is empty")
	}
	if cfg.Name == "" {
		cfg.Name = cfg.Hostname
	}
	if cfg.AcceptRate == 0 {
		cfg.AcceptRate = DefaultAcceptRate
	}
	if cfg.AcceptBurst == 0 {
		cfg.AcceptBurst = DefaultAcceptBurst
	}
	if cfg.AcceptRate < 0 || cfg.AcceptBurst < 0 {
		return errors.New("node: a negative accept rate or burst")
	}
	return nil
}

// checkHostname accepts a DNS name or an IP address, and nothing with a
// scheme, a port or a path in it.
func checkHostname(h string) error {
	if h == "" {
		return errors.New("node: no hostname; give the name clients reach this node by")
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return nil
	}
	if len(h) > 253 {
		return fmt.Errorf("node: hostname %q is too long", h)
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("node: %q is not a hostname", h)
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return fmt.Errorf("node: %q is not a hostname", h)
			}
		}
	}
	return nil
}

// isLoopback reports whether a listen address names a loopback host. An
// empty host means every interface, which is not loopback.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// verbosef returns a logf for messages that may name clients' addresses:
// the node's own in Verbose mode, and nothing otherwise.
func (n *Node) verbosef(prefix string) func(string, ...any) {
	if !n.cfg.Verbose {
		return func(string, ...any) {}
	}
	return func(format string, args ...any) { n.logf(prefix+format, args...) }
}

// logHop logs a hop connection. Without Verbose nothing names a machine
// beyond the targets the operator listed, as cathop does.
func (n *Node) logHop(e hop.Event) {
	switch {
	case n.cfg.Verbose:
		n.logf("hop: %s", e)
	case errors.Is(e.Err, hop.ErrNotAllowed):
		n.logf("hop: refused a request for %q, which is not on the hop's list", e.Target)
	case e.Err != nil && e.Target != "":
		n.logf("hop: could not reach %s: %v", e.Target, e.Err)
	}
}

// serve starts every server.
func (n *Node) serve() {
	// The HTTP server's own errors ("TLS handshake error from <addr>")
	// name clients, so they are kept only in Verbose mode.
	errorLog := log.New(io.Discard, "", 0)
	if n.cfg.Verbose {
		errorLog = log.New(logfWriter(n.verbosef("http: ")), "", 0)
	}
	// HTTP/1.1 only. The relay and the WebSocket upgrade take over the
	// connection, which HTTP/2 has no way to give them, and a browser that
	// negotiated h2 might try its WebSocket over it (RFC 8441).
	var http1 http.Protocols
	http1.SetHTTP1(true)

	tlsCfg := &tls.Config{
		MinVersion:     tls.VersionTLS12,
		NextProtos:     []string{"http/1.1"},
		GetCertificate: n.certs.get,
	}
	if n.certs.acme != nil {
		tlsCfg.NextProtos = append(tlsCfg.NextProtos, acme.ALPNProto)
	}
	// Append the relay's meta certificate, as derper does, which lets a DERP
	// client skip a round trip. Not on an ACME challenge, which must see
	// exactly the certificate the CA asked for.
	n.derp.ModifyTLSConfigToAddMetaCert(tlsCfg)
	withMeta := tlsCfg.GetCertificate
	tlsCfg.GetCertificate = func(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if len(hi.SupportedProtos) == 1 && hi.SupportedProtos[0] == acme.ALPNProto {
			return n.certs.get(hi)
		}
		return withMeta(hi)
	}

	n.mainSrv = &http.Server{
		Handler:  n.mainHandler(),
		ErrorLog: errorLog,
		// As derper sets them. For the relay these bound only the TLS
		// handshake and the upgrade request, since a hijacked connection
		// has its deadlines cleared; without them stuck handshakes pile up.
		// The web app lifts the write deadline for its large files.
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   30 * time.Second,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 16 << 10,
		Protocols:      &http1,
	}
	n.goServe("HTTPS", func() error { return n.mainSrv.Serve(tls.NewListener(n.mainLn, tlsCfg)) })

	if n.httpLn != nil {
		n.httpSrv = &http.Server{
			Handler:        n.port80Handler(),
			ErrorLog:       errorLog,
			ReadTimeout:    30 * time.Second,
			WriteTimeout:   30 * time.Second,
			IdleTimeout:    time.Minute,
			MaxHeaderBytes: 16 << 10,
			Protocols:      &http1,
		}
		n.goServe("HTTP", func() error { return n.httpSrv.Serve(n.httpLn) })
	}
	if n.hop != nil {
		n.goServe("hop", func() error { return n.hop.Serve(n.hopLn) })
	}
	if n.stun != nil {
		n.goServe("STUN", n.stun.Serve)
	}
}

// goServe runs a server until it stops. If it stops on its own, the node
// fails and closes.
func (n *Node) goServe(what string, serve func() error) {
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		err := serve()
		if n.closing.Load() || errors.Is(err, http.ErrServerClosed) {
			return
		}
		if err == nil {
			err = errors.New("stopped")
		}
		n.fail(fmt.Errorf("node: the %s server: %w", what, err))
	}()
}

func (n *Node) fail(err error) {
	n.errMu.Lock()
	if n.err == nil {
		n.err = err
	}
	n.errMu.Unlock()
	// Not Close itself: it waits for this goroutine.
	go n.Close()
}

// mainHandler routes the HTTPS listener.
func (n *Node) mainHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/derp", derpserver.AddWebSocketSupport(n.derp, derpserver.Handler(n.derp)))
	// The same probe at both paths: clients of different ages use either.
	mux.HandleFunc("/derp/probe", derpserver.ProbeHandler)
	mux.HandleFunc("/derp/latency-check", derpserver.ProbeHandler)
	mux.HandleFunc("/generate_204", derpserver.ServeNoContent)
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		// Invitation links are paths on this origin; no crawler should
		// ever follow one, though a fetch would find nothing to burn.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "User-agent: *\nDisallow: /\n")
	})
	if n.broker != nil {
		mux.Handle("/api/i", n.broker)
		mux.Handle("/api/i/", n.broker)
	} else {
		noBroker := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "this node runs no invitation broker", http.StatusNotFound)
		}
		mux.HandleFunc("/api/i", noBroker)
		mux.HandleFunc("/api/i/", noBroker)
	}
	if n.web != nil {
		mux.Handle("/", n.web)
	} else {
		mux.HandleFunc("/", n.about)
	}
	return mux
}

// about answers / on a node that serves no web app.
func (n *Node) about(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header())
	if invitationPath.MatchString(r.URL.Path) {
		// A short link, opened in a browser, on a node that does not
		// serve the browser app. The person who opened it was sent
		// something; tell them how to get it.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, invitationPage)
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	var b strings.Builder
	b.WriteString("This is a catnode, a server for catdrop (https://github.com/kirillleventcov/catdrop).\n\n")
	b.WriteString("It relays WireGuard traffic between catdrop peers (DERP), which it cannot read")
	if n.broker != nil {
		b.WriteString(",\nand holds sealed invitations, which it cannot open")
	}
	b.WriteString(".\n")
	if n.cfg.Operator != "" {
		fmt.Fprintf(&b, "\nOperated by %s.\n", n.cfg.Operator)
	}
	b.WriteString("\nIf you were given this address as an invitation, it is opened with the catdrop program:\n" +
		"copy the whole address, with everything after the #, and run\n\n" +
		"    catdrop get '<the address>'\n")
	io.WriteString(w, b.String())
}

// invitationPath matches the path of a short link.
var invitationPath = regexp.MustCompile(`^/i/[A-Za-z0-9_-]{1,64}$`)

// invitationPage is what a short link shows in a browser on a node without
// the browser app. It has no script: the link's key is in the address after
// the '#', which a page that runs nothing cannot read or send anywhere.
const invitationPage = `<!doctype html>
<html lang="en">
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>A catdrop invitation</title>
<style>
  :root { color-scheme: light dark; }
  body { font: 16px/1.5 system-ui, sans-serif; max-width: 34rem; margin: 12vh auto; padding: 0 1.25rem; }
  h1 { font-size: 1.35rem; margin: 0 0 1rem; }
  code { font: 0.95em ui-monospace, monospace; }
  pre { padding: 0.75rem 1rem; border: 1px solid; border-radius: 6px; overflow-x: auto; }
  p { margin: 0 0 1rem; }
</style>
<h1>Someone sent you files with catdrop</h1>
<p>This address is an invitation to receive them, straight from the sender's
computer. This server does not offer the in-browser receiver, so the
invitation is opened with the catdrop program.</p>
<p>Copy the whole address of this page from the address bar, including
everything after the <code>#</code>, and run:</p>
<pre><code>catdrop get '&lt;the address&gt;'</code></pre>
<p>catdrop is free software:
<a href="https://github.com/kirillleventcov/catdrop" rel="noreferrer">github.com/kirillleventcov/catdrop</a>.
Nothing has been downloaded by opening this page, and the invitation has not
been used.</p>
`

// port80Handler routes the plain HTTP listener.
func (n *Node) port80Handler() http.Handler {
	mux := http.NewServeMux()
	// Tailscale clients check for a captive portal over plain HTTP.
	mux.HandleFunc("/generate_204", derpserver.ServeNoContent)
	base := "https://" + n.hostPort()
	var redirect http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "use HTTPS", http.StatusBadRequest)
			return
		}
		// To the node's own name, not the request's Host: nothing a client
		// sends picks where it is sent.
		http.Redirect(w, r, base+r.URL.RequestURI(), http.StatusMovedPermanently)
	})
	if n.certs.acme != nil {
		redirect = n.certs.acme.HTTPHandler(redirect)
	}
	mux.Handle("/", redirect)
	return mux
}

// hostPort is the node's HTTPS origin's authority: the hostname, with the
// port unless it is 443.
func (n *Node) hostPort() string {
	port := n.mainLn.Addr().(*net.TCPAddr).Port
	if port == 443 {
		if strings.Contains(n.cfg.Hostname, ":") {
			return "[" + n.cfg.Hostname + "]"
		}
		return n.cfg.Hostname
	}
	return net.JoinHostPort(n.cfg.Hostname, strconv.Itoa(port))
}

// describe works out the node's region and registry entry from the
// addresses it actually listens on.
func (n *Node) describe() error {
	mainPort := n.mainLn.Addr().(*net.TCPAddr).Port
	stunPort := -1
	if n.stun != nil {
		stunPort = n.stun.LocalAddr().(*net.UDPAddr).Port
	}
	dn := &tailcfg.DERPNode{
		Name:     "catnode",
		RegionID: RegionID,
		HostName: n.cfg.Hostname,
		DERPPort: mainPort,
		STUNPort: stunPort,
		CertName: n.certs.pin,
	}
	if n.httpLn != nil && n.httpLn.Addr().(*net.TCPAddr).Port == 80 {
		dn.CanPort80 = true
	}
	reg := &tailcfg.DERPRegion{
		RegionID:   RegionID,
		RegionCode: "catnode",
		RegionName: n.cfg.Name,
		Nodes:      []*tailcfg.DERPNode{dn},
	}
	b, err := json.Marshal(reg)
	if err != nil {
		return err
	}
	n.regionJSON = b

	e := Entry{
		Name:     n.cfg.Name,
		Operator: n.cfg.Operator,
		Country:  n.cfg.Country,
		Relay:    n.hostPort(),
	}
	switch {
	case n.stun == nil:
		e.STUNPort = -1
	case stunPort != 3478:
		e.STUNPort = stunPort
	}
	if n.hopLn != nil {
		e.Hop = net.JoinHostPort(n.cfg.Hostname, strconv.Itoa(n.hopLn.Addr().(*net.TCPAddr).Port))
	}
	if n.broker != nil {
		e.Broker = "https://" + n.hostPort()
	}
	n.entry = e
	return nil
}

// Entry is a node's entry in a registry of nodes: what a client needs to
// use it, and who runs it. The JSON field names are the registry's format.
type Entry struct {
	// Name is the node's display name.
	Name string `json:"name"`
	// Operator is who runs it.
	Operator string `json:"operator"`
	// Country is where it runs, ISO 3166-1 alpha-2.
	Country string `json:"country,omitempty"`
	// Relay is the DERP relay, as host, or host:port when the port is not
	// 443.
	Relay string `json:"relay"`
	// STUNPort is the STUN port: omitted means 3478, -1 means none.
	STUNPort int `json:"stun_port,omitempty"`
	// Hop is the hop, as host:port, if the node runs one.
	Hop string `json:"hop,omitempty"`
	// Broker is the base URL of the invitation broker, which also serves
	// the web app, if the node runs one.
	Broker string `json:"broker,omitempty"`
}

// SetHopAllow replaces what the hop extends connections to, as host[:port]
// entries; the node itself stays allowed. It takes effect for requests read
// from then on. A list with a malformed entry is rejected whole.
func (n *Node) SetHopAllow(list []string) error {
	if n.hop == nil {
		return errors.New("node: this node runs no hop")
	}
	n.allowMu.Lock()
	defer n.allowMu.Unlock()
	if err := n.hop.SetAllow(append([]string{n.hopSelf}, list...)); err != nil {
		return err
	}
	n.hopAllow = append([]string(nil), list...)
	return nil
}

// HopAllow returns the hop's list as last set, without the node itself.
func (n *Node) HopAllow() []string {
	n.allowMu.Lock()
	defer n.allowMu.Unlock()
	return append([]string(nil), n.hopAllow...)
}

// Addr returns the HTTPS listener's address.
func (n *Node) Addr() net.Addr { return n.mainLn.Addr() }

// HTTPAddr returns the plain HTTP listener's address, or nil.
func (n *Node) HTTPAddr() net.Addr { return addrOf(n.httpLn) }

// HopAddr returns the hop's address, or nil.
func (n *Node) HopAddr() net.Addr { return addrOf(n.hopLn) }

// STUNAddr returns the STUN server's address, or nil.
func (n *Node) STUNAddr() net.Addr {
	if n.stun == nil {
		return nil
	}
	return n.stun.LocalAddr()
}

func addrOf(ln net.Listener) net.Addr {
	if ln == nil {
		return nil
	}
	return ln.Addr()
}

// RegionJSON returns the relay's region as tailcfg.DERPRegion JSON, the form
// catdrop send --relay-region takes. In Dev mode it pins the certificate by hash.
func (n *Node) RegionJSON() []byte { return bytes.Clone(n.regionJSON) }

// Entry returns the node's registry entry.
func (n *Node) Entry() Entry { return n.entry }

// RelayKey returns the relay's public key.
func (n *Node) RelayKey() key.NodePublic { return n.derp.PublicKey() }

// DevCertFile returns the path of the dev certificate, PEM, which a client
// can be told to trust; empty outside Dev mode.
func (n *Node) DevCertFile() string { return n.certs.devCert }

// RegionFile returns the path of the region file written in Dev mode; empty
// outside it.
func (n *Node) RegionFile() string {
	if !n.cfg.Dev {
		return ""
	}
	return filepath.Join(n.cfg.DataDir, regionFile)
}

// Done is closed once the node has stopped.
func (n *Node) Done() <-chan struct{} { return n.done }

// Err returns why the node stopped on its own, or nil.
func (n *Node) Err() error {
	n.errMu.Lock()
	defer n.errMu.Unlock()
	return n.err
}

// Close stops the node: it stops accepting, gives requests in flight a few
// seconds, and drops every relay and hop connection. It returns Err.
func (n *Node) Close() error {
	n.closeOnce.Do(func() {
		n.closing.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		var wg sync.WaitGroup
		for _, srv := range []*http.Server{n.mainSrv, n.httpSrv} {
			if srv == nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				if srv.Shutdown(ctx) != nil {
					srv.Close()
				}
			}()
		}
		wg.Wait()
		if n.hopLn != nil {
			n.hopLn.Close()
		}
		n.stopCtx()
		// Relay connections were hijacked from the HTTP server, which no
		// longer tracks them; closing the relay drops them.
		n.derp.Close()
		if n.broker != nil {
			n.broker.Close()
		}
		n.wg.Wait()
		if n.web != nil {
			n.web.Close()
		}
		close(n.done)
	})
	return n.Err()
}

// limitedListener closes connections beyond its rate as soon as they are
// accepted. Like derper's, it accepts and closes rather than leaving them
// queued, which tells a client something is wrong and keeps the kernel's
// queue short. Unlike derper's, it never returns an error for a refused
// connection, which would make http.Server.Serve stop altogether.
type limitedListener struct {
	net.Listener
	lim *rate.Limiter
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.lim.Allow() {
			return c, nil
		}
		c.Close()
	}
}

// logfWriter adapts a logf to an io.Writer, a line per Write.
type logfWriter func(string, ...any)

func (f logfWriter) Write(p []byte) (int, error) {
	f("%s", strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}
