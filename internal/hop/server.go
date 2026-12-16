//go:build !js

package hop

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Server is a hop: it accepts TLS connections and extends each one to a
// listed host:port.
type Server struct {
	// TLSConfig holds the hop's certificate. Required.
	TLSConfig *tls.Config

	// Allow lists the host:port pairs, normalized as ParseList does, that
	// the hop extends connections to: other hops and relays. A request for
	// anything else is refused.
	//
	// It is read once, by the first Serve, and only if SetAllow has not
	// been called. To change the list while the hop runs, use SetAllow.
	Allow []string

	// Dial makes the onward connection, and resolves its name. If nil, a
	// net.Dialer does, and refuses addresses that are not public unless
	// AllowPrivate is set.
	Dial DialFunc

	// AllowPrivate lets the hop extend to loopback, private and link-local
	// addresses. It is for testing on one machine.
	//
	// The list says which names a hop extends to, but a name resolves to
	// whatever its owner points it at. A hop whose list comes from a
	// registry would otherwise forward into its operator's own machine or
	// network for anyone able to get a name listed, so by default the
	// address a name resolved to is checked at the moment of connecting,
	// and refused unless it is a public one.
	AllowPrivate bool

	// OwnPorts lists the TCP ports the hop may connect to on this machine
	// itself: the relay it shares a node with, and nothing else. A target
	// that turns out to be one of this machine's own addresses is refused
	// on any other port, so that a name on the list cannot be pointed at
	// the hop's own public address to reach a service there that only a
	// firewall in front of the machine was keeping people out of.
	OwnPorts []int

	// Log, if set, receives one Event for each connection.
	Log func(Event)

	// allow is the list in force, swapped whole by SetAllow so that a
	// connection sees either the old list or the new one, never a mix.
	allow atomic.Pointer[map[string]bool]
}

// SetAllow replaces the list of host:port pairs the hop extends to, taking
// effect for every request read from then on; connections already extended
// are left alone. It is safe to call while Serve runs, and before it.
//
// Unlike Allow, the list may be empty: a hop whose list is refreshed from
// elsewhere then refuses everything until the next refresh, rather than
// failing open or stopping. A list with a malformed entry is rejected
// whole, and the list in force stays as it was.
func (s *Server) SetAllow(list []string) error {
	m, err := allowSet(list)
	if err != nil {
		return err
	}
	s.allow.Store(&m)
	return nil
}

func allowSet(list []string) (map[string]bool, error) {
	m := make(map[string]bool, len(list))
	for _, a := range list {
		hp, err := parseHostPort(a)
		if err != nil {
			return nil, err
		}
		m[hp] = true
	}
	return m, nil
}

// allowed reports whether target, already normalized, is on the list in
// force.
func (s *Server) allowed(target string) bool {
	m := s.allow.Load()
	return m != nil && (*m)[target]
}

// Event is what a hop learns from one connection: the machine it came from
// and the one it went to, its two neighbours.
type Event struct {
	From   string // the previous machine, ip:port
	Target string // where it asked to be extended to; empty if it never asked
	Local  string // this hop's end of the onward connection; empty if none
	To     string // the next machine, ip:port; empty if none
	Err    error  // why the hop refused or failed the connection, if it did
}

func (e Event) String() string {
	if e.Err != nil && e.Target != "" {
		return fmt.Sprintf("from %s to %s: %v", e.From, e.Target, e.Err)
	}
	if e.Err != nil {
		return fmt.Sprintf("from %s: %v", e.From, e.Err)
	}
	return fmt.Sprintf("from %s to %s (%s -> %s)", e.From, e.Target, e.Local, e.To)
}

// ErrPrivateTarget is an Event's Err when a listed name resolved to an
// address that is not public, and AllowPrivate is not set.
var ErrPrivateTarget = errors.New("hop: the target resolves to an address that is not public")

// refusePrivate is a net.Dialer's Control: it sees the address actually being
// connected to, after any name was resolved, which is the only point where
// the check cannot be sidestepped by a name that resolves differently the
// second time.
func (s *Server) refusePrivate(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrPrivateTarget, address)
	}
	if !publicAddr(ap.Addr()) {
		return fmt.Errorf("%w: %s", ErrPrivateTarget, ap.Addr())
	}
	if ownAddr(ap.Addr()) && !slices.Contains(s.OwnPorts, int(ap.Port())) {
		return fmt.Errorf("%w: %s is this machine, and port %d is not one the hop serves it on",
			ErrPrivateTarget, ap.Addr(), ap.Port())
	}
	return nil
}

// ownAddrs caches this machine's interface addresses for a short while: they
// are asked for on every connection, and change rarely.
var ownAddrs struct {
	mu    sync.Mutex
	at    time.Time
	addrs map[netip.Addr]bool
}

// ownAddr reports whether a is an address of one of this machine's network
// interfaces. A machine behind address translation does not have its public
// address on an interface, and this cannot see that one.
func ownAddr(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	ownAddrs.mu.Lock()
	defer ownAddrs.mu.Unlock()
	if ownAddrs.addrs == nil || time.Since(ownAddrs.at) > time.Minute {
		m := map[netip.Addr]bool{}
		if ifaddrs, err := net.InterfaceAddrs(); err == nil {
			for _, ia := range ifaddrs {
				if p, err := netip.ParsePrefix(ia.String()); err == nil {
					m[p.Addr().Unmap().WithZone("")] = true
				}
			}
		}
		ownAddrs.addrs, ownAddrs.at = m, time.Now()
	}
	return ownAddrs.addrs[a]
}

// notPublic4 lists the IPv4 ranges, beyond those netip can name itself, that
// are never another operator's public machine.
var notPublic4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT, and Tailscale
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("192.88.99.0/24"),  // 6to4 relays
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, and broadcast
}

// global6 is the one block IPv6 addresses on the public internet are given
// out from. Everything outside it is special: loopback, link-local, private,
// and the several ways of writing an IPv4 address as an IPv6 one, which
// would otherwise each have to be remembered here.
var global6 = netip.MustParsePrefix("2000::/3")

// notPublic6 lists what inside global6 is still not a public machine.
var notPublic6 = []netip.Prefix{
	netip.MustParsePrefix("2001::/23"),     // protocol assignments: Teredo, ORCHID, benchmarking
	netip.MustParsePrefix("2001:db8::/32"), // documentation
	netip.MustParsePrefix("2002::/16"),     // 6to4: an IPv4 address in disguise
	netip.MustParsePrefix("3fff::/20"),     // documentation
}

// publicAddr reports whether a is an address another operator's hop or relay
// could really be at.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() ||
		a.IsLinkLocalUnicast() || a.IsUnspecified() || a.IsMulticast() {
		return false
	}
	special := notPublic4
	if a.Is6() {
		if !global6.Contains(a) {
			return false
		}
		special = notPublic6
	}
	for _, p := range special {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// ErrNotAllowed is an Event's Err when a connection asked for a host:port
// that is not on the hop's list.
var ErrNotAllowed = errors.New("hop: the target is not on this hop's list")

const (
	// setupTimeout bounds the TLS handshake and the request after it.
	setupTimeout = 30 * time.Second
	// dialTimeout bounds the onward connection.
	dialTimeout = 30 * time.Second
	// maxRequest bounds the size of a request.
	maxRequest = 4 << 10
)

// Serve accepts connections on ln until it is closed.
func (s *Server) Serve(ln net.Listener) error {
	if s.TLSConfig == nil {
		return errors.New("hop: no certificate")
	}
	if s.allow.Load() == nil {
		allow, err := allowSet(s.Allow)
		if err != nil {
			return err
		}
		if len(allow) == 0 {
			return errors.New("hop: nothing to forward to; list the hops and relays this hop may extend to")
		}
		// A SetAllow that raced this one wins: it is the newer list.
		s.allow.CompareAndSwap(nil, &allow)
	}
	cfg := s.TLSConfig.Clone()
	cfg.MinVersion = max(cfg.MinVersion, tls.VersionTLS13)
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(c, cfg)
	}
}

func (s *Server) handle(raw net.Conn, cfg *tls.Config) {
	defer raw.Close()
	ev := Event{From: raw.RemoteAddr().String()}
	fail := func(err error) {
		ev.Err = err
		s.log(ev)
	}

	raw.SetDeadline(time.Now().Add(setupTimeout))
	c := tls.Server(raw, cfg)
	if err := c.Handshake(); err != nil {
		fail(fmt.Errorf("TLS handshake: %w", err))
		return
	}
	defer c.Close()
	lr := &io.LimitedReader{R: c, N: maxRequest}
	br := bufio.NewReader(lr)
	req, err := http.ReadRequest(br)
	if err != nil {
		fail(fmt.Errorf("reading the request: %w", err))
		return
	}
	lr.N = math.MaxInt64
	if req.Method != http.MethodConnect {
		io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		fail(fmt.Errorf("hop: a %s request, not CONNECT", req.Method))
		return
	}
	// For CONNECT the request target is the authority, host:port.
	ev.Target = req.RequestURI
	target, err := parseHostPort(req.RequestURI)
	if err != nil || !s.allowed(target) {
		io.WriteString(c, "HTTP/1.1 403 Forbidden\r\n\r\n")
		fail(ErrNotAllowed)
		return
	}

	dial := s.Dial
	if dial == nil {
		var d net.Dialer
		if !s.AllowPrivate {
			d.Control = s.refusePrivate
		}
		dial = d.DialContext
	}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	up, err := dial(ctx, "tcp", target)
	cancel()
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		fail(err)
		return
	}
	defer up.Close()
	ev.Local, ev.To = up.LocalAddr().String(), up.RemoteAddr().String()
	s.log(ev)

	raw.SetDeadline(time.Time{})
	if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, br); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	// Neither DERP nor HTTP half-closes, so one direction ending ends the
	// connection; the deferred closes unblock the other.
	<-done
}

func (s *Server) log(e Event) {
	if s.Log != nil {
		s.Log(e)
	}
}
