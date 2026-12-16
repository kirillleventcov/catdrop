//go:build !js

package hop

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":              true,
		"2606:4700:4700::1111": true,
		"127.0.0.1":            false,
		"::1":                  false,
		"10.1.2.3":             false,
		"172.16.0.1":           false,
		"192.168.1.1":          false,
		"169.254.169.254":      false, // cloud metadata services
		"100.100.100.100":      false,
		"0.0.0.0":              false,
		"255.255.255.255":      false,
		"224.0.0.1":            false,
		"fe80::1":              false,
		"fd7a:115c:a1e0::53":   false,
		"::ffff:127.0.0.1":     false, // IPv4-mapped loopback
		"::ffff:8.8.8.8":       true,
		"64:ff9b::7f00:1":      false, // NAT64 for 127.0.0.1
		"2002:7f00:1::":        false, // 6to4 for 127.0.0.1
		"198.18.0.1":           false,
		"192.0.2.1":            false,
		"::7f00:1":             false, // IPv4-compatible, for 127.0.0.1
		"::a9fe:a9fe":          false, // the same, for 169.254.169.254
		"::ffff:0:7f00:1":      false, // SIIT, for 127.0.0.1
		"fec0::1":              false, // site-local
		"2001::1":              false, // Teredo
		"100::1":               false, // discard
		"2a00:1450:4001::64":   true,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

// TestRefusePrivateStopsTheDial checks the rule where it is enforced: on the
// address a dialer is about to connect to, whatever name led there.
func TestRefusePrivateStopsTheDial(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	d := net.Dialer{Control: (&Server{}).refusePrivate}
	// "localhost" is a name, so only a check made after resolving sees that
	// it is the loopback address.
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	for _, target := range []string{ln.Addr().String(), net.JoinHostPort("localhost", port)} {
		c, err := d.DialContext(context.Background(), "tcp", target)
		if err == nil {
			c.Close()
			t.Errorf("dialing %s succeeded; a private address must be refused", target)
			continue
		}
		if !errors.Is(err, ErrPrivateTarget) {
			t.Errorf("dialing %s: %v, want ErrPrivateTarget", target, err)
		}
	}

	// Without the rule the same dial goes through.
	var plain net.Dialer
	c, err := plain.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("the control dial failed: %v", err)
	}
	c.Close()
}

// TestRefusesOwnAddressOffItsPorts: a hop does not connect to its own machine
// except on the ports it was told it serves there.
func TestRefusesOwnAddressOffItsPorts(t *testing.T) {
	ownAddrs.mu.Lock()
	ownAddrs.addrs = map[netip.Addr]bool{netip.MustParseAddr("8.8.4.4"): true}
	ownAddrs.at = time.Now()
	ownAddrs.mu.Unlock()
	defer func() {
		ownAddrs.mu.Lock()
		ownAddrs.addrs = nil
		ownAddrs.mu.Unlock()
	}()

	s := &Server{OwnPorts: []int{443}}
	if err := s.refusePrivate("tcp", "8.8.4.4:443", nil); err != nil {
		t.Errorf("the hop's own relay port was refused: %v", err)
	}
	if err := s.refusePrivate("tcp", "8.8.4.4:6379", nil); !errors.Is(err, ErrPrivateTarget) {
		t.Errorf("another port on the hop's own address: %v, want ErrPrivateTarget", err)
	}
	if err := s.refusePrivate("tcp", "[::ffff:8.8.4.4]:6379", nil); !errors.Is(err, ErrPrivateTarget) {
		t.Errorf("the same, written as an IPv4-mapped address: %v, want ErrPrivateTarget", err)
	}
	if err := s.refusePrivate("tcp", "8.8.8.8:6379", nil); err != nil {
		t.Errorf("another machine's address was refused: %v", err)
	}
}
