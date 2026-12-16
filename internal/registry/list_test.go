package registry

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestValidateAcceptsGoodList(t *testing.T) {
	if err := testList().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateNodeRules(t *testing.T) {
	tests := []struct {
		name string
		mod  func(n *Node)
		want string // substring of the error
	}{
		// Names.
		{"empty name", func(n *Node) { n.Name = "" }, "name must be"},
		{"upper-case name", func(n *Node) { n.Name = "Alpha" }, "name must be"},
		{"name with dot", func(n *Node) { n.Name = "a.b" }, "name must be"},
		{"name leading hyphen", func(n *Node) { n.Name = "-a" }, "name must be"},
		{"name too long", func(n *Node) { n.Name = strings.Repeat("a", 33) }, "name must be"},

		// Operator text.
		{"empty operator", func(n *Node) { n.Operator = "" }, "is empty"},
		{"operator too long", func(n *Node) { n.Operator = strings.Repeat("x", 65) }, "the cap is 64"},
		{"operator escape", func(n *Node) { n.Operator = "Al\x1b[31mice" }, "non-printable"},
		{"operator newline", func(n *Node) { n.Operator = "Al\nice" }, "non-printable"},
		{"operator DEL", func(n *Node) { n.Operator = "Al\x7fice" }, "non-printable"},
		{"operator C1 control", func(n *Node) { n.Operator = "Al\u0085ice" }, "non-printable"},
		{"operator bidi override", func(n *Node) { n.Operator = "Al\u202eice" }, "non-printable"},
		{"operator bidi isolate", func(n *Node) { n.Operator = "Al\u2066ice" }, "non-printable"},
		{"operator zero-width space", func(n *Node) { n.Operator = "Al\u200bice" }, "non-printable"},
		{"operator BOM", func(n *Node) { n.Operator = "\ufeffAlice" }, "non-printable"},
		{"operator no-break space", func(n *Node) { n.Operator = "Al\u00a0ice" }, "non-printable"},
		{"operator invalid UTF-8", func(n *Node) { n.Operator = "Al\xffice" }, "UTF-8"},
		{"operator leading space", func(n *Node) { n.Operator = " Alice" }, "leading or trailing"},

		// Country.
		{"lower-case country", func(n *Node) { n.Country = "de" }, "country"},
		{"three-letter country", func(n *Node) { n.Country = "DEU" }, "country"},

		// Relay.
		{"empty relay", func(n *Node) { n.Relay = "" }, "relay"},
		{"relay with https scheme", func(n *Node) { n.Relay = "https://derp.alpha.example" }, "relay"},
		{"relay with path", func(n *Node) { n.Relay = "derp.alpha.example/derp" }, "relay"},
		{"relay with userinfo", func(n *Node) { n.Relay = "u@derp.alpha.example" }, "relay"},
		{"relay upper case", func(n *Node) { n.Relay = "DERP.alpha.example" }, "lower case"},
		{"relay single label", func(n *Node) { n.Relay = "derp" }, "needs a dot"},
		{"relay localhost", func(n *Node) { n.Relay = "localhost:443" }, "needs a dot"},
		{"relay trailing dot", func(n *Node) { n.Relay = "derp.alpha.example." }, "empty or over-long label"},
		{"relay underscore", func(n *Node) { n.Relay = "derp_1.alpha.example" }, "may contain only"},
		{"relay label hyphen", func(n *Node) { n.Relay = "-derp.alpha.example" }, "starts or ends"},
		{"relay long label", func(n *Node) { n.Relay = strings.Repeat("a", 64) + ".example" }, "over-long label"},
		{"relay too long", func(n *Node) { n.Relay = strings.Repeat("abcdefghi.", 26) + "example" }, "too long"},
		{"relay unicode host", func(n *Node) { n.Relay = "dérp.alpha.example" }, "may contain only"},
		{"relay numeric shorthand", func(n *Node) { n.Relay = "127.1" }, "last label starts with a letter"},
		{"relay hex shorthand", func(n *Node) { n.Relay = "0x7f.0x1" }, "last label starts with a letter"},
		{"relay bad IPv4", func(n *Node) { n.Relay = "256.1.1.1" }, "last label starts with a letter"},
		{"relay IPv4 leading zero", func(n *Node) { n.Relay = "198.051.100.7" }, "last label starts with a letter"},
		{"relay unbracketed IPv6", func(n *Node) { n.Relay = "2001:db8::7" }, "brackets"},
		{"relay bracketed IPv4", func(n *Node) { n.Relay = "[198.51.100.7]" }, "brackets"},
		{"relay bracketed name", func(n *Node) { n.Relay = "[derp.alpha.example]" }, "brackets"},
		{"relay unclosed bracket", func(n *Node) { n.Relay = "[2001:db8::7" }, "unclosed"},
		{"relay non-canonical IPv6", func(n *Node) { n.Relay = "[2001:0db8::7]" }, "write the address as"},
		{"relay upper IPv6", func(n *Node) { n.Relay = "[2001:DB8::7]" }, "lower case"},
		{"relay IPv6 zone", func(n *Node) { n.Relay = "[fe80::1%en0]" }, "zone"},
		{"relay IPv4-mapped", func(n *Node) { n.Relay = "[::ffff:198.51.100.7]" }, "IPv4-mapped"},
		{"relay unspecified", func(n *Node) { n.Relay = "0.0.0.0" }, "not a unicast"},
		{"relay multicast", func(n *Node) { n.Relay = "[ff02::1]" }, "not a unicast"},
		{"relay port zero", func(n *Node) { n.Relay = "derp.alpha.example:0" }, "port"},
		{"relay port too big", func(n *Node) { n.Relay = "derp.alpha.example:65536" }, "port"},
		{"relay port leading zero", func(n *Node) { n.Relay = "derp.alpha.example:0443" }, "port"},
		{"relay port signed", func(n *Node) { n.Relay = "derp.alpha.example:+443" }, "port"},
		{"relay empty port", func(n *Node) { n.Relay = "derp.alpha.example:" }, "port"},
		{"relay junk after bracket", func(n *Node) { n.Relay = "[2001:db8::7]x" }, "not host or host:port"},
		{"relay with space", func(n *Node) { n.Relay = "derp.alpha.example " }, "relay"},

		// STUN.
		{"stun port negative", func(n *Node) { n.STUNPort = -2 }, "stun_port"},
		{"stun port too big", func(n *Node) { n.STUNPort = 65536 }, "stun_port"},

		// Hop.
		{"hop without port", func(n *Node) { n.Hop = "derp.alpha.example" }, "needs a port"},
		{"hop with scheme", func(n *Node) { n.Hop = "https://derp.alpha.example:8443" }, "hop"},
		{"hop bad host", func(n *Node) { n.Hop = "hop:8443" }, "needs a dot"},

		// Broker.
		{"broker no scheme", func(n *Node) { n.Broker = "drop.alpha.example" }, "https://"},
		{"broker ftp", func(n *Node) { n.Broker = "ftp://drop.alpha.example" }, "https://"},
		{"broker upper scheme", func(n *Node) { n.Broker = "HTTPS://drop.alpha.example" }, "https://"},
		{"broker http public", func(n *Node) { n.Broker = "http://drop.alpha.example" }, "loopback"},
		{"broker http localhost name", func(n *Node) { n.Broker = "http://localhost:8080" }, "needs a dot"},
		{"broker path", func(n *Node) { n.Broker = "https://drop.alpha.example/x" }, "no path"},
		{"broker double slash", func(n *Node) { n.Broker = "https://drop.alpha.example//" }, "no path"},
		{"broker query", func(n *Node) { n.Broker = "https://drop.alpha.example/?a=b" }, "no path"},
		{"broker empty query", func(n *Node) { n.Broker = "https://drop.alpha.example?" }, "no path"},
		{"broker fragment", func(n *Node) { n.Broker = "https://drop.alpha.example#x" }, "no path"},
		{"broker userinfo", func(n *Node) { n.Broker = "https://u:p@drop.alpha.example" }, "no path"},
		{"broker percent", func(n *Node) { n.Broker = "https://drop%2ealpha.example" }, "no path"},
		{"broker backslash", func(n *Node) { n.Broker = `https://drop.alpha.example\@evil.example` }, "no path"},
		{"broker bad port", func(n *Node) { n.Broker = "https://drop.alpha.example:99999" }, "port"},
		{"broker empty host", func(n *Node) { n.Broker = "https://" }, "broker"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := testList()
			tt.mod(&l.Nodes[0])
			err := l.Validate()
			if err == nil {
				t.Fatalf("accepted %+v", l.Nodes[0])
			}
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("error does not wrap ErrInvalid: %v", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not mention %q", err, tt.want)
			}
		})
	}
}

func TestValidateAcceptsEdgeForms(t *testing.T) {
	tests := []struct {
		name string
		mod  func(n *Node)
	}{
		{"relay with explicit port", func(n *Node) { n.Relay = "derp.alpha.example:443" }},
		{"relay max port", func(n *Node) { n.Relay = "derp.alpha.example:65535" }},
		{"relay IPv4", func(n *Node) { n.Relay = "203.0.113.9" }},
		{"relay IPv6 no port", func(n *Node) { n.Relay = "[2001:db8::9]" }},
		{"relay punycode", func(n *Node) { n.Relay = "xn--drp-bma.alpha.example" }},
		{"relay numeric labels", func(n *Node) { n.Relay = "1.2.alpha.example" }},
		{"no country", func(n *Node) { n.Country = "" }},
		{"no hop", func(n *Node) { n.Hop = "" }},
		{"no broker", func(n *Node) { n.Broker = "" }},
		{"no stun", func(n *Node) { n.STUNPort = -1 }},
		{"broker trailing slash", func(n *Node) { n.Broker = "https://drop.alpha.example/" }},
		{"broker http loopback v4", func(n *Node) { n.Broker = "http://127.0.0.1:8080" }},
		{"broker http loopback v6", func(n *Node) { n.Broker = "http://[::1]:8080/" }},
		{"operator unicode", func(n *Node) { n.Operator = "Zoë Ünlü (日本)" }},
		{"operator inner spaces", func(n *Node) { n.Operator = "Alice  and Bob" }},
		{"name 32 chars", func(n *Node) { n.Name = strings.Repeat("a", 31) + "-" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := testList()
			tt.mod(&l.Nodes[0])
			if err := l.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestValidateListRules(t *testing.T) {
	many := make([]Node, MaxNodes+1)
	for i := range many {
		many[i] = Node{Name: fmt.Sprintf("n%d", i), Operator: "O", Relay: fmt.Sprintf("r%d.example", i)}
	}
	tests := []struct {
		name string
		mod  func(l *List)
		want error
		msg  string
	}{
		{"version 0", func(l *List) { l.V = 0 }, ErrVersion, "version 0"},
		{"version 2", func(l *List) { l.V = 2 }, ErrVersion, "version 2"},
		{"empty name", func(l *List) { l.Name = "" }, ErrInvalid, "name"},
		{"name with escape", func(l *List) { l.Name = "x\x1b]0;pwned\x07" }, ErrInvalid, "non-printable"},
		{"no issued", func(l *List) { l.Issued = time.Time{} }, ErrInvalid, "required"},
		{"no expires", func(l *List) { l.Expires = time.Time{} }, ErrInvalid, "required"},
		{"expires equals issued", func(l *List) { l.Expires = l.Issued }, ErrInvalid, "not after"},
		{"expires before issued", func(l *List) { l.Expires = l.Issued.Add(-time.Hour) }, ErrInvalid, "not after"},
		{"no nodes", func(l *List) { l.Nodes = nil }, ErrInvalid, "no nodes"},
		{"too many nodes", func(l *List) { l.Nodes = many }, ErrInvalid, "cap is 4096"},
		{"duplicate name", func(l *List) { l.Nodes[1].Name = "alpha" }, ErrInvalid, "appears twice"},
		{"shared relay host", func(l *List) { l.Nodes[1].Relay = "derp.alpha.example:9443" }, ErrInvalid, "claimed by both"},
		{"hop on another node's relay host", func(l *List) { l.Nodes[1].Hop = "derp.alpha.example:9000" }, ErrInvalid, "claimed by both"},
		{"shared hop IP", func(l *List) { l.Nodes[3].Hop = "198.51.100.7:9000" }, ErrInvalid, "claimed by both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := testList()
			tt.mod(l)
			err := l.Validate()
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if !strings.Contains(err.Error(), tt.msg) {
				t.Errorf("error %q does not mention %q", err, tt.msg)
			}
		})
	}

	t.Run("exactly MaxNodes", func(t *testing.T) {
		l := testList()
		l.Nodes = many[:MaxNodes]
		if err := l.Validate(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("shared broker is fine", func(t *testing.T) {
		l := testList()
		l.Nodes[1].Broker = l.Nodes[0].Broker
		if err := l.Validate(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("nil list", func(t *testing.T) {
		var l *List
		if err := l.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	})
}

func TestNodeHelpers(t *testing.T) {
	ns := testNodes()
	tests := []struct {
		n    Node
		host string
		port int
		addr string
		stun int
	}{
		{ns[0], "derp.alpha.example", 443, "derp.alpha.example:443", 3478},
		{ns[1], "derp.bravo.example", 8443, "derp.bravo.example:8443", -1},
		{ns[2], "198.51.100.7", 443, "198.51.100.7:443", 3479},
		{ns[3], "2001:db8::7", 443, "[2001:db8::7]:443", 3478},
		{Node{Relay: "not valid"}, "", 0, "", 3478},
	}
	for _, tt := range tests {
		h, p := tt.n.RelayHostPort()
		if h != tt.host || p != tt.port {
			t.Errorf("%q: RelayHostPort = %q, %d; want %q, %d", tt.n.Relay, h, p, tt.host, tt.port)
		}
		if a := tt.n.RelayAddr(); a != tt.addr {
			t.Errorf("%q: RelayAddr = %q, want %q", tt.n.Relay, a, tt.addr)
		}
		if s := tt.n.STUN(); s != tt.stun {
			t.Errorf("%q: STUN = %d, want %d", tt.n.Relay, s, tt.stun)
		}
	}

	if n, ok := Lookup(ns, "charlie"); !ok || n.Operator != "Carol" {
		t.Errorf("Lookup(charlie) = %+v, %v", n, ok)
	}
	if _, ok := Lookup(ns, "zulu"); ok {
		t.Error("Lookup found a node that is not there")
	}
}
