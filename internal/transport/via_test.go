//go:build !js

package transport

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"tailscale.com/tailcfg"
)

// TestConnectProxy checks that the relay proxy forwards to listed relays
// only, since any local process can reach it.
func TestConnectProxy(t *testing.T) {
	dialed := make(chan string, 1)
	p, err := newConnectProxy(func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed <- addr
		c, s := net.Pipe()
		go func() { io.Copy(s, s) }() // echo
		return c, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	p.allow("Relay.Example.")

	roundTrip := func(req string) (*http.Response, net.Conn) {
		t.Helper()
		c, err := net.Dial("tcp", p.url().Host)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, req)
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("%q: %v", req, err)
		}
		return resp, c
	}

	for req, want := range map[string]int{
		"GET http://relay.example/ HTTP/1.1\r\nHost: relay.example\r\n\r\n":                   http.StatusMethodNotAllowed,
		"CONNECT other.example:443 HTTP/1.1\r\nHost: other.example:443\r\n\r\n":               http.StatusForbidden,
		"CONNECT other.example:443 HTTP/1.1\r\nHost: relay.example:443\r\n\r\n":               http.StatusForbidden,
		"CONNECT relay.example.attacker.test:443 HTTP/1.1\r\nHost: relay.example:443\r\n\r\n": http.StatusForbidden,
	} {
		resp, c := roundTrip(req)
		c.Close()
		if resp.StatusCode != want {
			t.Errorf("%q: got %s, want %d", req, resp.Status, want)
		}
	}
	select {
	case addr := <-dialed:
		t.Fatalf("a refused request dialed %s", addr)
	default:
	}

	resp, c := roundTrip("CONNECT relay.example:443 HTTP/1.1\r\nHost: relay.example:443\r\n\r\n")
	defer c.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT to a listed relay: %s", resp.Status)
	}
	if addr := <-dialed; addr != "relay.example:443" {
		t.Errorf("dialed %q, want the name unresolved", addr)
	}
	io.WriteString(c, "ping")
	b := make([]byte, 4)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
		t.Errorf("tunnel echoed %q, %v", b, err)
	}
}

func TestViaRegion(t *testing.T) {
	reg := &tailcfg.DERPRegion{RegionID: 1, Nodes: []*tailcfg.DERPNode{
		{Name: "1a", HostName: "relay.example", IPv4: "192.0.2.1", IPv6: "2001:db8::1", STUNPort: -1, CanPort80: true},
		{Name: "1s", HostName: "stun.example", STUNOnly: true},
	}}
	for _, published := range []bool{true, false} {
		p := &connectProxy{hosts: map[string]bool{}}
		got, err := viaRegion(p, reg, published)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Nodes) != 1 {
			t.Fatalf("published=%v: got %d nodes, want the STUN-only one dropped", published, len(got.Nodes))
		}
		// netcheck's direct probes must go to loopback without a lookup,
		// and there must be one, or magicsock rebinds.
		n := got.Nodes[0]
		sink := n.IPv4
		if published {
			sink = n.STUNTestIP
			if n.IPv4 != "" || n.IPv6 != "" {
				t.Errorf("published node keeps its IP addresses: %+v", n)
			}
		} else if n.IPv6 != "none" {
			t.Errorf("client node probes IPv6: %+v", n)
		}
		if sink != "127.0.0.1" || n.STUNPort < 0 || n.CanPort80 || !n.IsTestNode() {
			t.Errorf("published=%v: probes not aimed at loopback: %+v", published, n)
		}
		if !p.allowed("relay.example") || p.allowed("stun.example") {
			t.Errorf("proxy allowlist is %v, want just relay.example", p.hosts)
		}
	}
	if n := reg.Nodes[0]; n.STUNPort != -1 || n.IPv4 != "192.0.2.1" || n.STUNTestIP != "" {
		t.Error("viaRegion modified its input")
	}

	p := &connectProxy{hosts: map[string]bool{}}
	bad := &tailcfg.DERPRegion{RegionID: 1, Nodes: []*tailcfg.DERPNode{{Name: "1a", IPv4: "192.0.2.1"}}}
	if _, err := viaRegion(p, bad, true); err == nil || !strings.Contains(err.Error(), "hostname") {
		t.Errorf("a node with no hostname: got %v, want an error", err)
	}
}

func TestForInvitation(t *testing.T) {
	id := NewClientIdentity()
	secret := []byte("0123456789abcdef0123456789abcdef")
	a, err := id.ForInvitation("tcAAAA", secret)
	if err != nil {
		t.Fatal(err)
	}
	again, err := id.ForInvitation("tcAAAA", secret)
	if err != nil {
		t.Fatal(err)
	}
	if a.PeerKey() != again.PeerKey() {
		t.Error("the same invitation gave two keys, so a reconnect could not resume")
	}
	if a.PeerKey() == id.PeerKey() {
		t.Error("the derived key is the persistent one")
	}
	if _, err := a.PeerKey().Raw(); err != nil {
		t.Errorf("the derived key is not a usable peer key: %v", err)
	}

	others := map[string]*ClientIdentity{}
	others["another token"], _ = id.ForInvitation("tcBBBB", secret)
	others["another secret"], _ = id.ForInvitation("tcAAAA", []byte("fedcba9876543210fedcba9876543210"))
	others["another client"], _ = NewClientIdentity().ForInvitation("tcAAAA", secret)
	for what, o := range others {
		if o.PeerKey() == a.PeerKey() {
			t.Errorf("%s gave the same key", what)
		}
	}
}
