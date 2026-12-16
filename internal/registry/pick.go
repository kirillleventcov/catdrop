package registry

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

var (
	// ErrNoRelay means no node meets the constraints PickRelay was given.
	ErrNoRelay = errors.New("registry: no suitable relay")

	// ErrHopCount means PickHops was asked for a number of hops outside 1
	// to MaxHops.
	ErrHopCount = errors.New("registry: unsupported number of hops")

	// ErrNoHops means no node other than the relay runs a hop.
	ErrNoHops = errors.New("registry: no node in the list runs a hop")

	// ErrHopOperators means fewer independent operators run hops than the
	// chain needs, counting every operator in the list.
	ErrHopOperators = errors.New("registry: too few independent operators run hops")

	// ErrHopRelayOperator means the list has enough hop operators only if
	// one of them is the relay's own operator, who must not be on the chain:
	// a hop run by whoever runs the relay sees both ends.
	ErrHopRelayOperator = errors.New("registry: too few hop operators besides the relay's")
)

// MaxHops is the longest chain PickHops builds. Each hop adds a round trip
// and a TLS layer; past three they buy nothing a client can measure.
const MaxHops = 3

// DefaultBest is how many of the best-ranked relays PickRelay chooses among
// when RelayOptions.Best is 0.
const DefaultBest = 3

// RelayOptions constrains PickRelay. The zero value picks uniformly at
// random among all nodes.
type RelayOptions struct {
	// NeedBroker admits only nodes that run a broker.
	NeedBroker bool

	// Country, if set, prefers nodes in that country (ISO 3166-1 alpha-2).
	// It is a preference: when no admissible node is there, any other is
	// picked.
	Country string

	// Exclude names nodes not to pick, such as one that just failed.
	Exclude []string

	// Rank, if set, scores each node; lower is better (a measured latency,
	// say). A node it returns false for is not picked at all, like a node
	// that did not answer a probe. PickRelay then chooses at random among
	// the Best lowest-scored nodes rather than always taking the first, so
	// that load spreads and no one operator sees every client nearby.
	Rank func(Node) (score float64, ok bool)

	// Best is how many of the best-ranked nodes to choose among; 0 means
	// DefaultBest. It is ignored without Rank.
	Best int
}

// PickRelay chooses a node to use as a relay.
//
// Admissible nodes are those not excluded, running a broker if NeedBroker,
// and accepted by Rank if set. Among them it prefers Country, then keeps the
// Best by Rank, and picks one of what is left uniformly at random. The
// randomness comes from crypto/rand: a predictable choice would let anyone
// who knows the list predict which relay a client uses.
//
// When nothing is admissible it returns an error wrapping ErrNoRelay that
// says which constraint emptied the field.
func PickRelay(nodes []Node, opts RelayOptions) (Node, error) {
	if len(nodes) == 0 {
		return Node{}, fmt.Errorf("%w: the list is empty", ErrNoRelay)
	}
	excluded := make(map[string]bool, len(opts.Exclude))
	for _, n := range opts.Exclude {
		excluded[n] = true
	}
	c := filter(nodes, func(n Node) bool { return !excluded[n.Name] })
	if len(c) == 0 {
		return Node{}, fmt.Errorf("%w: every node is excluded", ErrNoRelay)
	}
	if opts.NeedBroker {
		c = filter(c, func(n Node) bool { return n.Broker != "" })
		if len(c) == 0 {
			return Node{}, fmt.Errorf("%w: no node left runs a broker", ErrNoRelay)
		}
	}
	type ranked struct {
		n     Node
		score float64
	}
	var rs []ranked
	if opts.Rank != nil {
		for _, n := range c {
			if s, ok := opts.Rank(n); ok && !math.IsNaN(s) {
				rs = append(rs, ranked{n, s})
			}
		}
		if len(rs) == 0 {
			return Node{}, fmt.Errorf("%w: no node left is usable (none answered?)", ErrNoRelay)
		}
		c = c[:0:0]
		for _, r := range rs {
			c = append(c, r.n)
		}
	}
	if cc := strings.ToUpper(strings.TrimSpace(opts.Country)); cc != "" {
		if in := filter(c, func(n Node) bool { return n.Country == cc }); len(in) > 0 {
			c = in
		}
	}
	if opts.Rank != nil {
		score := make(map[string]float64, len(rs))
		for _, r := range rs {
			score[r.n.Name] = r.score
		}
		// Shuffle first so the stable sort breaks ties at random.
		shuffle(c)
		sort.SliceStable(c, func(i, j int) bool { return score[c[i].Name] < score[c[j].Name] })
		best := opts.Best
		if best <= 0 {
			best = DefaultBest
		}
		if len(c) > best {
			c = c[:best]
		}
	}
	return c[randIntn(len(c))], nil
}

// PickHops chooses a chain of n hops, first to last, for a client whose
// last hop extends to relay. n is 1 to MaxHops; 2 is the normal case, since
// then no single hop sees both the client's address and its relay.
//
// The rules, none of them ever relaxed:
//
//   - only nodes with a Hop are used, and never the relay node itself;
//   - no two hops share an operator;
//   - no hop shares an operator with the relay.
//
// Operators are compared without regard to case, surrounding space or runs
// of inner space. It picks n operators uniformly at random among those
// eligible, then one node of each uniformly at random. Choosing operators
// first means an operator listed with many nodes is not proportionally more
// likely to be on a chain.
//
// When the rules cannot be met it returns an error wrapping ErrHopCount,
// ErrNoHops, ErrHopRelayOperator or ErrHopOperators, saying which rule
// failed, so the caller can tell its user what protection is unavailable
// rather than quietly using a weaker chain.
func PickHops(nodes []Node, relay Node, n int) ([]Node, error) {
	if n < 1 || n > MaxHops {
		return nil, fmt.Errorf("%w: %d (want 1 to %d)", ErrHopCount, n, MaxHops)
	}
	relayOp := operatorKey(relay.Operator)
	byOp := make(map[string][]Node)
	var ops []string // in list order, so the shuffle below is the only randomness
	sameOpHops := 0
	for _, x := range nodes {
		if x.Hop == "" || x.Name == relay.Name {
			continue
		}
		k := operatorKey(x.Operator)
		if k == relayOp {
			sameOpHops++
			continue
		}
		if _, ok := byOp[k]; !ok {
			ops = append(ops, k)
		}
		byOp[k] = append(byOp[k], x)
	}
	switch {
	case len(ops) == 0 && sameOpHops == 0:
		return nil, fmt.Errorf("%w (besides the relay %q itself)", ErrNoHops, relay.Name)
	case len(ops) < n && len(ops)+min(sameOpHops, 1) >= n:
		return nil, fmt.Errorf("%w: a %d-hop chain needs %d operators other than the relay's (%q), "+
			"the list has %d", ErrHopRelayOperator, n, n, relay.Operator, len(ops))
	case len(ops) < n:
		return nil, fmt.Errorf("%w: a %d-hop chain needs %d different operators, the list has %d "+
			"(not counting the relay's)", ErrHopOperators, n, n, len(ops))
	}
	shuffle(ops)
	chain := make([]Node, n)
	for i, op := range ops[:n] {
		group := byOp[op]
		chain[i] = group[randIntn(len(group))]
	}
	return chain, nil
}

// HopTargets returns every host:port a hop in this network may be asked to
// extend to, sorted, for a hop operator to derive cathop's allowlist from
// the list: every node's hop, every relay, and every broker (at its port, or
// 443 for https and 80 for http).
//
// self names the node the hop belongs to, or is "" for a hop not in the
// list. Given self, the hops and relays of nodes run by self's operator are
// left out: a client following PickHops' rules never asks a hop to extend to
// its own operator's machines, so allowing it would only widen the hop.
// Brokers are always kept, whoever runs them.
//
// IP-literal targets that are not global unicast (loopback, private,
// link-local and the like) are left out too. Without that, whoever holds the
// registry key could make every hop that trusts it forward into its own
// machine or LAN. That protects only against literals: a name in the list
// can still resolve to such an address, so the hop must also refuse, after
// resolving, to connect to one.
func HopTargets(nodes []Node, self string) ([]string, error) {
	return hopTargets(nodes, self, false)
}

// HopTargetsLocal is HopTargets for a test network on one machine or one
// private network: it keeps the IP-literal targets that are not public,
// which is all such a network has. A hop on the internet must not use it.
func HopTargetsLocal(nodes []Node, self string) ([]string, error) {
	return hopTargets(nodes, self, true)
}

func hopTargets(nodes []Node, self string, private bool) ([]string, error) {
	var selfOp string
	if self != "" {
		n, ok := Lookup(nodes, self)
		if !ok {
			return nil, fmt.Errorf("registry: node %q is not in the list", self)
		}
		selfOp = operatorKey(n.Operator)
	}
	set := make(map[string]bool)
	add := func(host string, port int) {
		if host == "" || port == 0 {
			return
		}
		if a, err := netip.ParseAddr(host); err == nil && !isPublicAddr(a) && !private {
			return
		}
		set[net.JoinHostPort(host, strconv.Itoa(port))] = true
	}
	for _, n := range nodes {
		if self == "" || operatorKey(n.Operator) != selfOp {
			add(n.RelayHostPort())
			if n.Hop != "" {
				if h, p, err := parseAddr(n.Hop, true); err == nil {
					add(h, p)
				}
			}
		}
		if n.Broker != "" {
			if h, p, err := parseBroker(n.Broker); err == nil {
				add(h, p)
			}
		}
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out, nil
}

// nonPublic lists ranges that pass netip's IsGlobalUnicast and IsPrivate
// tests but still lead somewhere a hop must not forward into: shared
// (carrier-grade NAT) space, which is also where Tailscale puts its nodes,
// and the IPv6 prefixes that embed an IPv4 address and so can be steered at
// a private one through a translator.
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // shared address space (CGNAT, Tailscale)
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("2002::/16"),      // 6to4
	netip.MustParsePrefix("fec0::/10"),      // deprecated site-local
}

func isPublicAddr(a netip.Addr) bool {
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.Is4In6() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// operatorKey is the form two operators are compared in: inner runs of
// space collapsed, then case-folded the way strings.EqualFold folds.
func operatorKey(s string) string {
	return foldKey(strings.Join(strings.Fields(s), " "))
}

// foldKey maps every rune to the smallest rune in its simple case-folding
// orbit, so foldKey(a) == foldKey(b) exactly when strings.EqualFold(a, b).
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < m {
				m = f
			}
		}
		return m
	}, s)
}

func filter(nodes []Node, keep func(Node) bool) []Node {
	var out []Node
	for _, n := range nodes {
		if keep(n) {
			out = append(out, n)
		}
	}
	return out
}

// randIntn returns a uniform random int in [0, n) from crypto/rand.
func randIntn(n int) int {
	if n <= 1 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		// crypto/rand does not fail on any supported platform; if it ever
		// did, a predictable choice is not an acceptable fallback.
		panic("registry: crypto/rand: " + err.Error())
	}
	return int(v.Int64())
}

func shuffle[T any](s []T) {
	for i := len(s) - 1; i > 0; i-- {
		j := randIntn(i + 1)
		s[i], s[j] = s[j], s[i]
	}
}
