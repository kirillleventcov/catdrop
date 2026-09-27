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
	Allow []string

	// Dial makes the onward connection, and resolves its name. If nil, a
	// net.Dialer does.
	Dial DialFunc

	// Log, if set, receives one Event for each connection.
	Log func(Event)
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
	allow := map[string]bool{}
	for _, a := range s.Allow {
		hp, err := parseHostPort(a)
		if err != nil {
			return err
		}
		allow[hp] = true
	}
	if len(allow) == 0 {
		return errors.New("hop: nothing to forward to; list the hops and relays this hop may extend to")
	}
	cfg := s.TLSConfig.Clone()
	cfg.MinVersion = max(cfg.MinVersion, tls.VersionTLS13)
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(c, cfg, allow)
	}
}

func (s *Server) handle(raw net.Conn, cfg *tls.Config, allow map[string]bool) {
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
	if err != nil || !allow[target] {
		io.WriteString(c, "HTTP/1.1 403 Forbidden\r\n\r\n")
		fail(ErrNotAllowed)
		return
	}

	dial := s.Dial
	if dial == nil {
		var d net.Dialer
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
