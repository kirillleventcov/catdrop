package registry

import "testing"

func TestNameFromHost(t *testing.T) {
	for host, want := range map[string]string{
		"relay.example.org": "relay-example-org",
		"Relay.Example.ORG": "relay-example-org",
		"ams1":              "ams1",
		"127.0.0.1":         "127-0-0-1",
		"[2001:db8::1]":     "2001-db8-1",
		"a..b":              "a-b",
		".":                 "",
		"":                  "",
		"a-very-long-hostname.with-many-labels.example.org": "a-very-long-hostname-with-many-l",
	} {
		got := NameFromHost(host)
		if got != want {
			t.Errorf("NameFromHost(%q) = %q, want %q", host, got, want)
		}
		if got != "" && !validNodeName(got) {
			t.Errorf("NameFromHost(%q) = %q, which is not a valid node name", host, got)
		}
	}
}

func TestNodeValidate(t *testing.T) {
	n := testNodes()[0]
	if err := n.Validate(); err != nil {
		t.Errorf("a node from a valid list: %v", err)
	}
	n.Name = "Not Valid"
	if err := n.Validate(); err == nil {
		t.Error("a node with a bad name validated")
	}
}

// TestLoopbackNodesShareAHost: a test network on one machine lists several
// nodes at the loopback address, which the one-host-per-node rule lets by.
func TestLoopbackNodesShareAHost(t *testing.T) {
	l := testList()
	l.Nodes = []Node{
		{Name: "one", Operator: "A", Relay: "127.0.0.1:3351", Hop: "127.0.0.1:8451"},
		{Name: "two", Operator: "B", Relay: "127.0.0.1:3352", Hop: "127.0.0.1:8452"},
	}
	if err := l.Validate(); err != nil {
		t.Errorf("two nodes on the loopback address: %v", err)
	}
}
