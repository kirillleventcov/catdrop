package registry

import (
	"testing"
	"time"
)

var (
	tIssued  = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tExpires = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	tNow     = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
)

func testNodes() []Node {
	return []Node{
		{Name: "alpha", Operator: "Alice", Country: "DE", Relay: "derp.alpha.example", Hop: "derp.alpha.example:8443", Broker: "https://drop.alpha.example"},
		{Name: "bravo", Operator: "Bob", Country: "NL", Relay: "derp.bravo.example:8443", STUNPort: -1, Hop: "hop.bravo.example:443"},
		{Name: "charlie", Operator: "Carol", Country: "SE", Relay: "198.51.100.7", STUNPort: 3479, Hop: "198.51.100.7:8443"},
		{Name: "delta", Operator: "Dave", Relay: "[2001:db8::7]:443", Hop: "[2001:db8::7]:8443", Broker: "https://drop.delta.example:8443/"},
	}
}

func testList() *List {
	return &List{V: Version, Name: "Test registry", Issued: tIssued, Expires: tExpires, Nodes: testNodes()}
}

func mustKey(t testing.TB) PrivateKey {
	t.Helper()
	k, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mustSign(t testing.TB, l *List, keys ...PrivateKey) []byte {
	t.Helper()
	doc, err := Sign(l, keys...)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return doc
}
