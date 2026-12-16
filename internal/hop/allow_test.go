//go:build !js

package hop_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/hop/hoptest"
)

// startHop runs s on a loopback listener and returns a chain through it,
// reached as h.test.
func startHop(t *testing.T, ca *hoptest.CA, s *hop.Server) *hop.Chain {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.TLSConfig = &tls.Config{Certificates: []tls.Certificate{ca.Leaf(t, "h.test")}}
	served := make(chan error, 1)
	go func() { served <- s.Serve(ln) }()
	t.Cleanup(func() {
		ln.Close()
		<-served
	})
	return &hop.Chain{
		Hops:    []string{named(t, "h.test", ln.Addr().String())},
		Dial:    hoptest.Resolving(map[string]netip.Addr{"h.test": loopback}),
		RootCAs: ca.Pool(),
	}
}

func refused(err error) bool { return err != nil && strings.Contains(err.Error(), "403") }

// TestSetAllowWhileServing changes the list under a running hop: a target
// added is reached from the next request on, and one dropped is refused.
func TestSetAllowWhileServing(t *testing.T) {
	ca := hoptest.NewCA(t)
	a, b := startEcho(t), startEcho(t)
	s := &hop.Server{Allow: []string{a.addr}, AllowPrivate: true}
	chain := startHop(t, ca, s)

	c, err := chain.DialContext(context.Background(), "tcp", a.addr)
	if err != nil {
		t.Fatalf("a target on the starting list: %v", err)
	}
	roundTrip(t, c, "before")
	if _, err := chain.DialContext(context.Background(), "tcp", b.addr); !refused(err) {
		t.Fatalf("a target not yet listed: got %v, want a refusal", err)
	}

	if err := s.SetAllow([]string{b.addr}); err != nil {
		t.Fatal(err)
	}
	// The connection extended under the old list is left alone.
	roundTrip(t, c, "still open")
	c.Close()
	if _, err := chain.DialContext(context.Background(), "tcp", a.addr); !refused(err) {
		t.Errorf("a target dropped from the list: got %v, want a refusal", err)
	}
	c, err = chain.DialContext(context.Background(), "tcp", b.addr)
	if err != nil {
		t.Fatalf("a target added to the list: %v", err)
	}
	roundTrip(t, c, "after")
	c.Close()

	// An empty list refuses everything, and the hop keeps running.
	if err := s.SetAllow(nil); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{a.addr, b.addr} {
		if _, err := chain.DialContext(context.Background(), "tcp", target); !refused(err) {
			t.Errorf("%s under an empty list: got %v, want a refusal", target, err)
		}
	}
	if err := s.SetAllow([]string{a.addr}); err != nil {
		t.Fatal(err)
	}
	c, err = chain.DialContext(context.Background(), "tcp", a.addr)
	if err != nil {
		t.Fatalf("after refilling an empty list: %v", err)
	}
	roundTrip(t, c, "refilled")
	c.Close()
}

// TestSetAllowBeforeServe lets a hop start with no static list at all, which
// Serve otherwise refuses.
func TestSetAllowBeforeServe(t *testing.T) {
	ca := hoptest.NewCA(t)
	echo := startEcho(t)
	s := &hop.Server{AllowPrivate: true}
	if err := s.SetAllow([]string{echo.addr}); err != nil {
		t.Fatal(err)
	}
	chain := startHop(t, ca, s)
	c, err := chain.DialContext(context.Background(), "tcp", echo.addr)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "ping")
	c.Close()
}

// TestSetAllowWins checks that Allow does not override an earlier SetAllow
// when Serve starts.
func TestSetAllowWins(t *testing.T) {
	ca := hoptest.NewCA(t)
	a, b := startEcho(t), startEcho(t)
	s := &hop.Server{Allow: []string{a.addr}, AllowPrivate: true}
	if err := s.SetAllow([]string{b.addr}); err != nil {
		t.Fatal(err)
	}
	chain := startHop(t, ca, s)
	if _, err := chain.DialContext(context.Background(), "tcp", a.addr); !refused(err) {
		t.Errorf("the static list was used over SetAllow's: got %v", err)
	}
	c, err := chain.DialContext(context.Background(), "tcp", b.addr)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c, "ping")
	c.Close()
}

// TestSetAllowRejectsBadEntry keeps the list in force when a replacement has
// a malformed entry.
func TestSetAllowRejectsBadEntry(t *testing.T) {
	ca := hoptest.NewCA(t)
	echo := startEcho(t)
	s := &hop.Server{Allow: []string{echo.addr}, AllowPrivate: true}
	chain := startHop(t, ca, s)
	if err := s.SetAllow([]string{"ok.test", "https://evil.test"}); err == nil {
		t.Fatal("SetAllow accepted a URL")
	}
	c, err := chain.DialContext(context.Background(), "tcp", echo.addr)
	if err != nil {
		t.Fatalf("the old list was lost: %v", err)
	}
	roundTrip(t, c, "ping")
	c.Close()
}

// TestSetAllowNormalizes applies the same normalization as Allow: case, a
// trailing dot, and the default port.
func TestSetAllowNormalizes(t *testing.T) {
	ca := hoptest.NewCA(t)
	var mu sync.Mutex
	var dialed []string
	s := &hop.Server{Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dialed = append(dialed, addr)
		mu.Unlock()
		return nil, errors.New("not dialing in this test")
	}}
	if err := s.SetAllow([]string{"Relay.Example."}); err != nil {
		t.Fatal(err)
	}
	chain := startHop(t, ca, s)
	_, err := chain.DialContext(context.Background(), "tcp", "relay.example:443")
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("got %v, want the hop to try and fail the onward dial", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "relay.example:443" {
		t.Errorf("the hop dialed %q, want relay.example:443", dialed)
	}
}

// TestSetAllowConcurrent swaps the list while requests run, for the race
// detector.
func TestSetAllowConcurrent(t *testing.T) {
	ca := hoptest.NewCA(t)
	echo := startEcho(t)
	s := &hop.Server{Allow: []string{echo.addr}, AllowPrivate: true}
	chain := startHop(t, ca, s)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			list := []string{echo.addr}
			if i%2 == 1 {
				list = []string{"other.test:1"}
			}
			if err := s.SetAllow(list); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for range 20 {
		c, err := chain.DialContext(context.Background(), "tcp", echo.addr)
		if err == nil {
			roundTrip(t, c, "ping")
			c.Close()
		} else if !refused(err) {
			t.Errorf("got %v, want success or a refusal", err)
		}
	}
	close(stop)
	wg.Wait()
}
