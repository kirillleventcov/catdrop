package registry

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

func countPicks(t *testing.T, runs int, pick func() (Node, error)) map[string]int {
	t.Helper()
	seen := map[string]int{}
	for range runs {
		n, err := pick()
		if err != nil {
			t.Fatal(err)
		}
		seen[n.Name]++
	}
	return seen
}

func keys(m map[string]int) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func TestPickRelay(t *testing.T) {
	nodes := testNodes()
	orig := testNodes()
	rank := func(n Node) (float64, bool) {
		return map[string]float64{"alpha": 1, "bravo": 2, "charlie": 3, "delta": 4}[n.Name], true
	}

	tests := []struct {
		name string
		opts RelayOptions
		want []string // exactly the set of nodes that must be picked over many runs
	}{
		{"uniform", RelayOptions{}, []string{"alpha", "bravo", "charlie", "delta"}},
		{"need broker", RelayOptions{NeedBroker: true}, []string{"alpha", "delta"}},
		{"exclude", RelayOptions{Exclude: []string{"alpha", "charlie", "nosuch"}}, []string{"bravo", "delta"}},
		{"country", RelayOptions{Country: "DE"}, []string{"alpha"}},
		{"country lower case", RelayOptions{Country: " de "}, []string{"alpha"}},
		{"country absent falls back", RelayOptions{Country: "FR"}, []string{"alpha", "bravo", "charlie", "delta"}},
		{"country is only a preference", RelayOptions{Country: "NL", NeedBroker: true}, []string{"alpha", "delta"}},
		{"rank default best 3", RelayOptions{Rank: rank}, []string{"alpha", "bravo", "charlie"}},
		{"rank best 2", RelayOptions{Rank: rank, Best: 2}, []string{"alpha", "bravo"}},
		{"rank best 1", RelayOptions{Rank: rank, Best: 1}, []string{"alpha"}},
		{"rank then exclude", RelayOptions{Rank: rank, Best: 1, Exclude: []string{"alpha"}}, []string{"bravo"}},
		{"rank drops unusable", RelayOptions{Best: 10, Rank: func(n Node) (float64, bool) {
			return 1, n.Name != "bravo"
		}}, []string{"alpha", "charlie", "delta"}},
		{"rank drops NaN", RelayOptions{Best: 10, Rank: func(n Node) (float64, bool) {
			if n.Name == "delta" {
				return math.NaN(), true
			}
			return 1, true
		}}, []string{"alpha", "bravo", "charlie"}},
		{"country before rank", RelayOptions{Country: "SE", Rank: rank, Best: 1}, []string{"charlie"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen := countPicks(t, 400, func() (Node, error) { return PickRelay(nodes, tt.opts) })
			if got := keys(seen); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("picked %v, want exactly %v", seen, tt.want)
			}
		})
	}
	if !reflect.DeepEqual(nodes, orig) {
		t.Error("PickRelay reordered or changed its input")
	}

	// Ties under Rank are broken at random, not by list order.
	flat := func(Node) (float64, bool) { return 1, true }
	seen := countPicks(t, 400, func() (Node, error) { return PickRelay(nodes, RelayOptions{Rank: flat, Best: 1}) })
	if len(seen) < 2 {
		t.Errorf("tied ranks always pick %v", seen)
	}

	fails := []struct {
		name  string
		nodes []Node
		opts  RelayOptions
		msg   string
	}{
		{"empty", nil, RelayOptions{}, "empty"},
		{"all excluded", nodes, RelayOptions{Exclude: []string{"alpha", "bravo", "charlie", "delta"}}, "excluded"},
		{"no broker left", nodes, RelayOptions{NeedBroker: true, Exclude: []string{"alpha", "delta"}}, "broker"},
		{"none usable", nodes, RelayOptions{Rank: func(Node) (float64, bool) { return 0, false }}, "usable"},
	}
	for _, tt := range fails {
		_, err := PickRelay(tt.nodes, tt.opts)
		if !errors.Is(err, ErrNoRelay) || !strings.Contains(err.Error(), tt.msg) {
			t.Errorf("%s: got %v", tt.name, err)
		}
	}
}

func hopNode(name, op string) Node {
	return Node{Name: name, Operator: op, Relay: "r." + name + ".example", Hop: "h." + name + ".example:8443"}
}

func TestPickHopsRules(t *testing.T) {
	relay := hopNode("relay", "Alice")
	nodes := []Node{
		relay, // the relay node itself runs a hop: never used
		hopNode("a2", " ALICE "),
		hopNode("b1", "Bob"),
		hopNode("b2", "bob"),
		hopNode("c1", "Carol"),
		hopNode("d1", "Dave"),
		{Name: "e1", Operator: "Eve", Relay: "r.e1.example"}, // no hop
	}
	orig := append([]Node(nil), nodes...)

	chains := map[string]int{}
	firsts := map[string]int{}
	for range 600 {
		chain, err := PickHops(nodes, relay, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(chain) != 2 {
			t.Fatalf("chain of %d", len(chain))
		}
		ops := map[string]bool{}
		for _, h := range chain {
			if h.Hop == "" || h.Name == relay.Name {
				t.Fatalf("chain uses %+v", h)
			}
			k := operatorKey(h.Operator)
			if k == operatorKey(relay.Operator) {
				t.Fatalf("hop %s shares the relay's operator", h.Name)
			}
			if ops[k] {
				t.Fatalf("two hops by %q in %v", h.Operator, chain)
			}
			ops[k] = true
		}
		chains[chain[0].Name+">"+chain[1].Name]++
		firsts[chain[0].Name]++
	}
	// Every eligible node shows up first, and ordered pairs vary.
	if got := keys(firsts); !reflect.DeepEqual(got, []string{"b1", "b2", "c1", "d1"}) {
		t.Errorf("first hops %v", firsts)
	}
	if len(chains) < 8 {
		t.Errorf("only %d distinct chains: %v", len(chains), chains)
	}
	if !reflect.DeepEqual(nodes, orig) {
		t.Error("PickHops changed its input")
	}

	// Three hops: Bob, Carol, Dave, in some order.
	chain, err := PickHops(nodes, relay, 3)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{operatorKey(chain[0].Operator), operatorKey(chain[1].Operator), operatorKey(chain[2].Operator)}
	sortStrings(got)
	if want := []string{operatorKey("Bob"), operatorKey("Carol"), operatorKey("Dave")}; !reflect.DeepEqual(got, want) {
		t.Errorf("3-hop operators %v", got)
	}
}

func TestPickHopsFailures(t *testing.T) {
	relay := hopNode("relay", "Alice")
	tests := []struct {
		name  string
		nodes []Node
		n     int
		want  error
		msg   string
	}{
		{"zero hops", []Node{hopNode("b", "Bob")}, 0, ErrHopCount, "want 1 to 3"},
		{"four hops", []Node{hopNode("b", "Bob")}, 4, ErrHopCount, "want 1 to 3"},
		{"no hops at all", []Node{relay, {Name: "x", Operator: "X", Relay: "r.x.example"}}, 1, ErrNoHops, ""},
		{"only the relay's own hop", []Node{relay}, 1, ErrNoHops, "besides the relay"},
		{"only the relay's operator", []Node{relay, hopNode("a2", "alice")}, 1, ErrHopRelayOperator, "other than the relay's"},
		{"relay's operator would make up the count", []Node{relay, hopNode("a2", "alice"), hopNode("b", "Bob")}, 2,
			ErrHopRelayOperator, "need"},
		{"one operator for two hops", []Node{relay, hopNode("b1", "Bob"), hopNode("b2", "BOB")}, 2,
			ErrHopOperators, "2 different operators, the list has 1"},
		{"two operators for three hops", []Node{relay, hopNode("b", "Bob"), hopNode("c", "Carol")}, 3,
			ErrHopOperators, "3 different operators, the list has 2"},
		{"operators differing only in spacing", []Node{relay, hopNode("b1", "Bob  Smith"), hopNode("b2", "bob smith")}, 2,
			ErrHopOperators, "the list has 1"},
		{"operators differing by Kelvin sign", []Node{relay, hopNode("k1", "Kim"), hopNode("k2", "Kim")}, 2,
			ErrHopOperators, "the list has 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chain, err := PickHops(tt.nodes, relay, tt.n)
			if !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.msg) || chain != nil {
				t.Fatalf("got %v, %v; want %v mentioning %q", chain, err, tt.want, tt.msg)
			}
		})
	}
	// Distinct failures are distinct errors.
	all := []error{ErrHopCount, ErrNoHops, ErrHopOperators, ErrHopRelayOperator}
	for i, a := range all {
		for j, b := range all {
			if i != j && errors.Is(a, b) {
				t.Errorf("%v is %v", a, b)
			}
		}
	}
}

func TestPickHopsWeighsOperatorsEqually(t *testing.T) {
	relay := hopNode("relay", "Alice")
	nodes := []Node{relay, hopNode("c", "Carol")}
	for i := range 9 {
		nodes = append(nodes, hopNode("b"+string(rune('0'+i)), "Bob"))
	}
	carol := 0
	const runs = 2000
	for range runs {
		chain, err := PickHops(nodes, relay, 1)
		if err != nil {
			t.Fatal(err)
		}
		if chain[0].Name == "c" {
			carol++
		}
	}
	// Carol is one operator of two, so about half; nine to one by node
	// count would give about a tenth. Bounds are > 8 sigma wide.
	if carol < 800 || carol > 1200 {
		t.Errorf("Carol picked %d of %d times, want about half", carol, runs)
	}
}

func TestHopTargets(t *testing.T) {
	nodes := testNodes()
	all := []string{
		"198.51.100.7:443", "198.51.100.7:8443",
		"[2001:db8::7]:443", "[2001:db8::7]:8443",
		"derp.alpha.example:443", "derp.alpha.example:8443",
		"derp.bravo.example:8443",
		"drop.alpha.example:443",
		"drop.delta.example:8443",
		"hop.bravo.example:443",
	}
	got, err := HopTargets(nodes, "")
	if err != nil || !reflect.DeepEqual(got, all) {
		t.Fatalf("HopTargets(all) = %v, %v\nwant %v", got, err, all)
	}

	// As alpha's hop: alpha's own relay and hop, and those of anyone else
	// run by Alice, are left out; Alice's broker stays.
	nodes = append(nodes, Node{Name: "alpha2", Operator: "alice", Relay: "r.alpha2.example", Hop: "h.alpha2.example:8443"})
	got, err = HopTargets(nodes, "alpha")
	want := []string{
		"198.51.100.7:443", "198.51.100.7:8443",
		"[2001:db8::7]:443", "[2001:db8::7]:8443",
		"derp.bravo.example:8443",
		"drop.alpha.example:443",
		"drop.delta.example:8443",
		"hop.bravo.example:443",
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("HopTargets(alpha) = %v, %v\nwant %v", got, err, want)
	}

	if _, err := HopTargets(nodes, "nosuch"); err == nil {
		t.Error("unknown self accepted")
	}

	// Non-public IP literals never make it onto a hop's allowlist.
	local := []Node{
		{Name: "lo", Operator: "Mallory", Relay: "127.0.0.1:22", Hop: "[::1]:6379", Broker: "http://127.0.0.1:8080"},
		{Name: "lan", Operator: "Mallory2", Relay: "10.1.2.3", Hop: "192.168.1.1:80"},
		{Name: "ll", Operator: "Mallory3", Relay: "169.254.169.254:80", Hop: "[fe80::1]:22"},
		{Name: "ula", Operator: "Mallory4", Relay: "[fd00::1]:22"},
		{Name: "cgnat", Operator: "Mallory5", Relay: "100.100.100.100", Hop: "[64:ff9b::a00:1]:22"},
		{Name: "sixtofour", Operator: "Mallory6", Relay: "[2002:a00:1::1]", Hop: "240.0.0.1:22"},
		{Name: "ok", Operator: "Olivia", Relay: "203.0.113.1", Hop: "[2001:db8::1]:8443"},
	}
	got, _ = HopTargets(local, "")
	if want := []string{"203.0.113.1:443", "[2001:db8::1]:8443"}; !reflect.DeepEqual(got, want) {
		t.Errorf("HopTargets(local) = %v, want %v", got, want)
	}
	if err := (&List{V: 1, Name: "x", Issued: tIssued, Expires: tExpires, Nodes: local}).Validate(); err != nil {
		t.Errorf("the local-address fixture should itself be a valid list: %v", err)
	}
}
