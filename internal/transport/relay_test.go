package transport

import (
	"strings"
	"testing"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
)

// TestNewIdentityForRelaysBuildsRegion checks the region in code, ports
// included, and that the token carries the ports to the client: a port that
// stayed behind on the sender would send every recipient to 443.
func TestNewIdentityForRelaysBuildsRegion(t *testing.T) {
	id, err := NewIdentityForRelays([]Relay{
		{Host: "derp.example.com"},
		{Host: " alt.example.com ", DERPPort: 8443, STUNPort: -1},
		{Host: "203.0.113.7", DERPPort: 444, STUNPort: 3479},
		{Host: "2001:db8::1"},
		{Host: "[2001:db8::2]", DERPPort: 8443},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		host       string
		derp, stun int
	}{
		{"derp.example.com", 0, 0},
		{"alt.example.com", 8443, -1},
		{"203.0.113.7", 444, 3479},
		{"2001:db8::1", 0, 0},
		{"2001:db8::2", 8443, 0},
	}

	parsed, err := tailcat.ParseConnBlob(id.pk.Public.ConnBlob())
	if err != nil {
		t.Fatalf("parsing the token we emit: %v", err)
	}
	for _, src := range []struct {
		what string
		ci   *tailcat.ConnInfo
	}{{"identity", &id.pk.Public}, {"token", &parsed}} {
		if len(src.ci.Region) != 1 {
			t.Fatalf("%s carries %d regions, want 1", src.what, len(src.ci.Region))
		}
		nodes := src.ci.Region[0].Nodes
		if len(nodes) != len(want) {
			t.Fatalf("%s's region has %d nodes, want %d", src.what, len(nodes), len(want))
		}
		for i, w := range want {
			n := nodes[i]
			if n.HostName != w.host || n.DERPPort != w.derp || n.STUNPort != w.stun {
				t.Errorf("%s node %d = {%q DERP %d STUN %d}, want {%q DERP %d STUN %d}",
					src.what, i, n.HostName, n.DERPPort, n.STUNPort, w.host, w.derp, w.stun)
			}
			if n.STUNOnly {
				t.Errorf("%s node %d is STUN-only; it could not relay", src.what, i)
			}
		}
		if src.ci.RegionID != 0 {
			t.Errorf("%s carries RegionID %d; clients would fetch a DERP map from Tailscale",
				src.what, src.ci.RegionID)
		}
	}
}

func TestNewIdentityForRelaysRejects(t *testing.T) {
	for _, tc := range []struct {
		name   string
		relays []Relay
		want   string
	}{
		{"no relays", nil, "at least one"},
		{"only blanks", []Relay{{Host: "  "}}, "at least one"},
		{"bare word", []Relay{{Host: "frankfurt"}}, "not a hostname"},
		{"DERP port too high", []Relay{{Host: "d.example.com", DERPPort: 65536}}, "DERP port"},
		{"DERP port negative", []Relay{{Host: "d.example.com", DERPPort: -1}}, "DERP port"},
		{"STUN port below -1", []Relay{{Host: "d.example.com", STUNPort: -2}}, "STUN port"},
		{"STUN port too high", []Relay{{Host: "d.example.com", STUNPort: 70000}}, "STUN port"},
		{"host with a port", []Relay{{Host: "d.example.com:443"}}, "not a hostname"},
	} {
		if _, err := NewIdentityForRelays(tc.relays); err == nil {
			t.Errorf("%s: accepted", tc.name)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err, tc.want)
		}
	}
}

// TestNewIdentityDelegates: the hostname-only form is the same region with
// default ports.
func TestNewIdentityDelegates(t *testing.T) {
	id, err := NewIdentity([]string{"a.example.com", "198.51.100.1"})
	if err != nil {
		t.Fatal(err)
	}
	nodes := id.pk.Public.Region[0].Nodes
	if len(nodes) != 2 || nodes[1].HostName != "198.51.100.1" {
		t.Fatalf("nodes = %+v", nodes)
	}
	for _, n := range nodes {
		if n.DERPPort != 0 || n.STUNPort != 0 {
			t.Errorf("node %s has ports %d/%d, want defaults", n.HostName, n.DERPPort, n.STUNPort)
		}
	}
}

// TestAllowOnlyValidates covers the checks AllowOnly makes before it touches
// the server: the real lock is exercised end to end in internal/e2e.
func TestAllowOnlyValidates(t *testing.T) {
	good := peerKeyOf(key.NewNode().Public())

	l := &tcListener{logf: t.Logf}
	if err := l.AllowOnly(); err == nil {
		t.Error("AllowOnly with no keys was accepted; it would lock the server to nobody")
	}
	if err := l.AllowOnly(good, "not-a-key"); err == nil {
		t.Error("a malformed key was accepted")
	}
	if err := l.AllowOnly(good, ""); err == nil {
		t.Error("an empty key was accepted")
	}
	if l.locked {
		t.Error("a rejected call left the listener locked")
	}

	locked := &tcListener{logf: t.Logf, locked: true}
	if err := locked.AllowOnly(good); err == nil {
		t.Error("a second lock was accepted; it could only widen the allowlist")
	}
}
