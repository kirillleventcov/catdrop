//go:build !js

package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/tailcfg"

	// Registers the hook through which the DERP client asks for a proxy
	// before dialing a relay. Without it the DERP client never consults one.
	_ "tailscale.com/feature/useproxy"
	"tailscale.com/net/tshttpproxy"
)

// EnableVia makes every tunnel this process starts reach its relay through
// dial, so the relay sees whatever address dial connects from (a Tor exit,
// or the last of a chain of hops) instead of this machine's.
//
// The DERP client only knows how to use an HTTP CONNECT proxy, so this starts
// one on the loopback interface, forwarding through dial, and points the DERP
// client at it. The point is set programmatically rather than through
// HTTPS_PROXY: the environment lookup skips loopback relay addresses and
// honours NO_PROXY, and either would silently send the connection direct.
//
// It covers the relay connection and netcheck's HTTPS probe of the relay,
// which share a dialer. netcheck's other probes, STUN and ICMP echo, cannot
// go through a CONNECT proxy, so via mode aims them at the loopback address
// instead; see viaRegion. Everything else the relay ever sees arrives inside
// those connections.
//
// It requires relay-only mode, since otherwise the peer is handed this
// machine's addresses directly and hiding them from the relay achieves
// little. Like that mode it is process-wide and one-way, and must be enabled
// before the first Listen or NewClient.
func EnableVia(dial DialFunc) error {
	modeMu.Lock()
	defer modeMu.Unlock()
	if viaProxy != nil {
		return errors.New("transport: a proxy is already set")
	}
	if started {
		return errors.New("transport: a proxy must be set before the first tunnel starts")
	}
	if !relayOnly {
		return errors.New("transport: a proxy needs relay-only mode, or the peer is told this machine's addresses anyway")
	}
	p, err := newConnectProxy(dial)
	if err != nil {
		return err
	}
	pu := p.url()
	// Every URL gets the proxy, loopback and NO_PROXY hosts included. The
	// proxy itself refuses anything but a relay a tunnel was started with.
	err = tshttpproxy.SetProxyFunc(func(*url.URL) (*url.URL, error) { return pu, nil })
	if err != nil {
		p.close()
		return fmt.Errorf("transport: pointing the relay connection at the proxy: %w", err)
	}
	viaProxy = p
	return nil
}

// netcheckSink is where netcheck's direct probes of a relay go in via mode.
const netcheckSink = "127.0.0.1"

// viaRegion returns the copy of reg a tunnel uses when a proxy is set, and
// lets its relays through the proxy. published says whether the copy is
// also handed to peers, as a server's is in its token.
//
// The DERP connection and netcheck's HTTPS probe go through the proxy, which
// reaches each relay by hostname and ignores its IP addresses. netcheck also
// probes each relay directly: STUN over UDP, and ICMP echo once UDP fails.
// Relay-only mode drops the UDP, but both probes first look the relay up
// with the local resolver, and an ICMP echo cannot cross a proxy at all. So
// the copy aims both at the loopback address, where they reveal nothing.
//
// Turning STUN off instead, with a STUN port of -1, is not enough. netcheck
// then reports that no IPv4 packet could be sent, and magicsock answers by
// rebinding its sockets after every check, which redials the relay each
// time. In relay-only mode each rebind also strands receive goroutines on a
// placeholder socket that magicsock never closes, and the engine can then
// never shut down.
//
// A published copy is aimed with STUNTestIP, which a token does not carry, so
// the token is the same as without a proxy. A client's copy comes from a
// token, so it cannot use that field; it gets a loopback IPv4 address
// instead, which is safe because the copy never leaves this process.
func viaRegion(p *connectProxy, reg *tailcfg.DERPRegion, published bool) (*tailcfg.DERPRegion, error) {
	out := reg.Clone() // copies the nodes too
	nodes := out.Nodes
	out.Nodes = nil
	for _, n := range nodes {
		if n.STUNOnly {
			continue
		}
		if n.HostName == "" {
			return nil, fmt.Errorf("transport: relay node %q has no hostname, which a proxy needs to reach it", n.Name)
		}
		if published {
			n.STUNTestIP = netcheckSink
			// The proxy resolves the hostname, so a peer can too.
			n.IPv4, n.IPv6 = "", ""
		} else {
			n.STUNTestIP = ""
			n.IPv4, n.IPv6 = netcheckSink, "none"
		}
		// A probe has to be sent somewhere; see above.
		n.STUNPort = max(n.STUNPort, 0)
		n.CanPort80 = false
		out.Nodes = append(out.Nodes, n)
	}
	if len(out.Nodes) == 0 {
		return nil, errors.New("transport: the relay region has no DERP nodes")
	}
	for _, n := range out.Nodes {
		p.allow(n.HostName)
	}
	return out, nil
}

// viaToken rewrites the relay region a token carries the way viaRegion does,
// for a client.
func viaToken(p *connectProxy, t Token) (Token, error) {
	ci, err := tailcat.ParseConnBlob(tailcat.ConnBlob(t))
	if err != nil {
		return "", fmt.Errorf("transport: parsing the token: %w", err)
	}
	if len(ci.Region) == 0 {
		// tailcat would fetch a DERP map to find the relay, directly.
		return "", errors.New("transport: the token does not embed its relay, so a proxy cannot reach it")
	}
	for i, r := range ci.Region {
		if ci.Region[i], err = viaRegion(p, r, false); err != nil {
			return "", err
		}
	}
	p.announce(ci.Region[0].Nodes[0].HostName)
	return Token(ci.ConnBlob()), nil
}

// connectProxy is the HTTP CONNECT proxy the DERP client is pointed at in via
// mode. It listens on the loopback interface and forwards through dial.
//
// It only forwards to relays a tunnel was started with. Any local process can
// reach its port, and without that limit it would let them use the upstream
// proxy, and its credentials, for anything.
type connectProxy struct {
	ln   net.Listener
	dial DialFunc

	mu    sync.Mutex
	hosts map[string]bool // relay hostnames, lower case
}

// connectTimeout bounds opening one upstream connection. Tor can take tens
// of seconds to build a circuit.
const connectTimeout = 60 * time.Second

func newConnectProxy(dial DialFunc) (*connectProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("transport: starting the relay proxy: %w", err)
	}
	p := &connectProxy{ln: ln, dial: dial, hosts: map[string]bool{}}
	go p.serve()
	return p, nil
}

// announce makes the line tshttpproxy prints about the proxy name the relay,
// and must run before the tunnel starts.
//
// tshttpproxy logs only its first proxy decision. Left alone, that is for a
// URL netmon merely asks about, Tailscale's control plane, and the line then
// reads as catdrop contacting it.
func (p *connectProxy) announce(host string) {
	tshttpproxy.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: host, Path: "/"}})
}

func (p *connectProxy) url() *url.URL { return &url.URL{Scheme: "http", Host: p.ln.Addr().String()} }

func (p *connectProxy) close() { p.ln.Close() }

func (p *connectProxy) allow(host string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hosts[normHost(host)] = true
}

func (p *connectProxy) allowed(host string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hosts[normHost(host)]
}

func normHost(h string) string { return strings.ToLower(strings.TrimSuffix(h, ".")) }

func (p *connectProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.handle(c)
	}
}

func (p *connectProxy) handle(c net.Conn) {
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	// The request target, not the Host header, is where the tunnel goes.
	target := req.URL.Host
	host, _, err := net.SplitHostPort(target)
	if err != nil || !p.allowed(host) {
		io.WriteString(c, "HTTP/1.1 403 Forbidden\r\n\r\n")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	up, err := p.dial(ctx, "tcp", target)
	cancel()
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer up.Close()
	c.SetReadDeadline(time.Time{})
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	// Anything the client sent after the request is already in br.
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, br); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	// DERP never half-closes, so one direction ending ends the tunnel; the
	// deferred closes unblock the other.
	<-done
}
