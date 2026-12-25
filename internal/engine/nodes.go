//go:build !js

package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kirillleventcov/catdrop/internal/registry"
	"github.com/kirillleventcov/catdrop/internal/transport"
)

// hopCount is how many hops Private puts between this machine and the relay.
// Two is the least that keeps any one of them from seeing both ends.
const hopCount = 2

// probeSample is how many public nodes a sender measures before choosing a
// relay. Measuring is a connection from this machine, so it tells each node
// measured that this address uses catdrop; a sample keeps that to a few.
const probeSample = 6

// probeTimeout bounds one measurement. A node slower than this to connect to
// is a poor relay anyway.
const probeTimeout = 2 * time.Second

// RegistryCache returns where verified node lists are kept between runs, or
// nil if there is nowhere to keep them.
func RegistryCache() *registry.Cache {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	return &registry.Cache{Dir: filepath.Join(dir, "catdrop", "registries")}
}

// Nodes returns the public nodes that n's registries list, for showing and
// choosing from. refresh fetches every registry again, however fresh its list.
//
// The requests take n's proxy if it names one, even though a transfer does so
// only when it is private: somebody who set up a proxy did not do it to have
// their address given away by a look at a list.
func (n Network) Nodes(ctx context.Context, refresh bool, warn func(format string, args ...any)) ([]registry.Node, error) {
	r, err := newRoute(Network{Via: n.Via, CA: n.CA}, false)
	if err != nil {
		return nil, err
	}
	return loadNodes(ctx, n.Registries, registryClient(r), refresh, warn)
}

// TimeNodes measures how quickly each node's relay answers, through n's proxy
// if it names one. Without a proxy, every one of them sees this machine's
// address.
func (n Network) TimeNodes(ctx context.Context, nodes []registry.Node) ([]registry.ProbeResult, error) {
	r, err := newRoute(Network{Via: n.Via}, false)
	if err != nil {
		return nil, err
	}
	timeout := 3 * time.Second
	if r.proxy != nil {
		timeout = 20 * time.Second // it may be Tor, which takes its time
	}
	return registry.Probe(ctx, nodes, r.dial, timeout), nil
}

// loadNodes returns the nodes every registry in refs lists, refreshing any
// list that has not been fetched for a while. hc makes the requests; nil is a
// default client that connects from this machine's own address.
//
// A registry that cannot be reached is reported through warn and skipped,
// and so is one whose last good list has expired. It is an error only when
// no registry yields a list.
func loadNodes(ctx context.Context, refs []string, hc *http.Client, force bool, warn func(format string, args ...any)) ([]registry.Node, error) {
	if len(refs) == 0 {
		return nil, errors.New("no registry of public nodes is configured")
	}
	cache := RegistryCache()
	now := time.Now()

	var nodes []registry.Node
	seenName := map[string]bool{}
	seenRelay := map[string]bool{}
	seenHost := map[string]bool{}
	var lastErr error
	for _, s := range refs {
		ref, err := registry.ParseRef(s)
		if err != nil {
			warn("ignoring a registry: %v", err)
			lastErr = err
			continue
		}
		var list *registry.List
		if !force && !cache.Stale(ref, now, registry.RefreshAfter) {
			list, _ = cache.Load(ref, now)
		}
		if list == nil {
			list, err = cache.Update(ctx, ref, hc, now)
			switch {
			case list == nil:
				warn("registry %s: %v", ref.URL, err)
				lastErr = err
				continue
			case err != nil:
				warn("registry %s could not be refreshed, so its last good list is used: %v", ref.URL, err)
			}
		}
		for _, n := range list.Nodes {
			// Two registries may list the same node. Keep the first, and keep
			// one machine from appearing as two under different names.
			// A registry holds each host to one node; two registries
			// together must too, or one machine listed in both under two
			// operators could be chosen as both hops of a chain.
			hosts := nodeHosts(n)
			taken := false
			for _, h := range hosts {
				taken = taken || seenHost[h]
			}
			if seenName[n.Name] || seenRelay[n.RelayAddr()] || taken {
				continue
			}
			seenName[n.Name], seenRelay[n.RelayAddr()] = true, true
			for _, h := range hosts {
				seenHost[h] = true
			}
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		if lastErr != nil {
			return nil, fmt.Errorf("no registry gave a list of nodes: %w", lastErr)
		}
		return nil, errors.New("no registry gave a list of nodes")
	}
	return nodes, nil
}

// nodeHosts returns the hosts n's relay and hop are on, lower case, leaving
// out loopback addresses: those name a test network on this machine, where
// every node shares the one host.
func nodeHosts(n registry.Node) []string {
	var out []string
	add := func(host string) {
		host = strings.ToLower(strings.Trim(host, "[]"))
		if a, err := netip.ParseAddr(host); err == nil && a.IsLoopback() {
			return
		}
		if host != "" {
			out = append(out, host)
		}
	}
	relay, _ := n.RelayHostPort()
	add(relay)
	if n.Hop != "" {
		if h, _, err := net.SplitHostPort(n.Hop); err == nil {
			add(h)
		}
	}
	return out
}

// hasRelay reports whether the settings name anywhere to rendezvous: a relay
// outright, or registries to choose one from.
func (n Network) hasRelay() bool {
	return len(n.Relay) > 0 || n.RelayRegion != "" || len(n.Registries) > 0
}

// warnNoHops says so when Private was asked for and nothing can supply the
// hops that would keep this machine's address from the relay.
func (n Network) warnNoHops(em *emitter) {
	if n.Private && n.Via == "" && len(n.Hops) == 0 && len(n.Registries) == 0 {
		em.warnf("private mode has no registry to choose hops from, so the relay will see this machine's " +
			"IP address. The other side still will not. Add a registry with 'catdrop nodes add', " +
			"or name hops of your own with --hops")
	}
}

// errNoRelay is what a sender with nowhere to rendezvous is told.
var errNoRelay = withCode(CodeSetup, errors.New("there is no relay to use. Add a registry of public nodes with "+
	"'catdrop nodes add <url>', or name a relay of your own with 'catdrop config set relay <hostname>'"))

// senderNet is everything a sender needs from the network settings.
type senderNet struct {
	route    *route
	identity *transport.Identity
	// broker is the base URL to store a short link at, or "".
	broker string
	// node names the public node chosen, or "" for a relay named outright.
	node string
}

// registryClient returns the HTTP client for fetching registries along r.
//
// A registry is a public static file, and fetching it says only that this
// address uses catdrop, so it goes direct unless there is a proxy. It cannot
// go through hops: they are chosen from what it says.
func registryClient(r *route) *http.Client {
	direct := &route{proxy: r.proxy, rootCAs: r.rootCAs, routed: r.proxy != nil}
	return direct.httpClient()
}

// autoHops reports whether Private should choose hops from the registries:
// when none were named and no proxy is hiding this machine already.
func (n Network) autoHops() bool {
	return n.Private && n.Via == "" && len(n.Hops) == 0 && len(n.Registries) > 0
}

// forSender resolves the settings into a relay, a route and a broker, and
// applies the route to this process. saved, if non-nil, is an identity to
// serve under, which already names its relay.
func (n Network) forSender(ctx context.Context, em *emitter, saved *transport.Identity) (*senderNet, error) {
	explicit := len(n.Relay) > 0 || n.RelayRegion != "" || saved != nil
	auto := n.autoHops()
	r, err := newRoute(n, auto)
	if err != nil {
		return nil, err
	}
	sn := &senderNet{route: r}

	var nodes []registry.Node
	if (!explicit || auto) && len(n.Registries) > 0 {
		nodes, err = loadNodes(ctx, n.Registries, registryClient(r), false, em.warnf)
		if err != nil && !explicit {
			return nil, withCode(CodeSetup, err)
		}
	}

	var relayNode *registry.Node
	if explicit {
		if sn.identity = saved; saved == nil {
			if sn.identity, err = identityFor(n); err != nil {
				return nil, err
			}
		}
		relayNode = nodeForRelays(nodes, sn.identity.RelayHosts())
	} else {
		if len(nodes) == 0 {
			return nil, errNoRelay
		}
		node, err := n.chooseRelay(ctx, nodes, r, auto)
		if err != nil {
			return nil, err
		}
		relayNode, sn.node = &node, node.Name
	}

	if auto {
		r.setHops(pickHops(nodes, relayNode, em))
	}

	if sn.identity == nil {
		// After the hops, so that the look at the relay's certificate takes
		// the same path as everything else this process sends it.
		host, port := relayNode.RelayHostPort()
		sn.identity, err = transport.NewIdentityForRelays([]transport.Relay{
			{Host: host, DERPPort: port, STUNPort: relayNode.STUNPort, CertPin: r.pin(ctx, host, port)},
		})
		if err != nil {
			return nil, err
		}
	}

	switch {
	case n.Broker == "none":
	case n.Broker != "":
		sn.broker = n.Broker
	case relayNode != nil && !explicit:
		sn.broker = relayNode.Broker
	}

	if err := r.enable(); err != nil {
		return nil, err
	}
	n.warnNoHops(em)
	announceRoute(r, "recipient", em)
	return sn, nil
}

// chooseRelay picks the public node a sender rendezvouses at.
func (n Network) chooseRelay(ctx context.Context, nodes []registry.Node, r *route, auto bool) (registry.Node, error) {
	if n.Node != "" {
		node, ok := registry.Lookup(nodes, n.Node)
		if !ok {
			var names []string
			for _, x := range nodes {
				names = append(names, x.Name)
			}
			return node, fmt.Errorf("no public node is named %q; the nodes are %s", n.Node, strings.Join(names, ", "))
		}
		return node, nil
	}

	// A node with a broker can also hand out a short link, so prefer one
	// unless the caller has a broker of its own or wants none.
	opts := registry.RelayOptions{NeedBroker: n.Broker == ""}

	if r.relayOnly {
		// Measuring would be a connection from this machine to every node
		// measured, which is what this mode exists to avoid. Choose blind.
		// With hops to come, prefer a relay that two independent hops can
		// actually reach.
		var fallback *registry.Node
		for range 8 {
			node, err := pickRelay(nodes, opts)
			if err != nil {
				if fallback != nil {
					// Every node has been tried and none has a chain
					// of hops to it. The first is as good as any; the
					// caller says what is lost.
					return *fallback, nil
				}
				return node, err
			}
			if fallback == nil {
				fallback = &node
			}
			if !auto {
				return node, nil
			}
			if _, err := registry.PickHops(nodes, node, hopCount); err == nil {
				return node, nil
			}
			opts.Exclude = append(opts.Exclude, node.Name)
		}
		return *fallback, nil
	}

	sample := append([]registry.Node(nil), nodes...)
	rand.Shuffle(len(sample), func(i, j int) { sample[i], sample[j] = sample[j], sample[i] })
	if len(sample) > probeSample {
		sample = sample[:probeSample]
	}
	var d net.Dialer
	results := registry.Probe(ctx, sample, d.DialContext, probeTimeout)
	if err := ctx.Err(); err != nil {
		return registry.Node{}, err
	}
	opts.Rank = registry.ScoreByLatency(results)
	node, err := pickRelay(sample, opts)
	if errors.Is(err, registry.ErrNoRelay) {
		return node, errors.New("none of the public nodes tried could be reached; " +
			"check the connection, or name one with --node")
	}
	return node, err
}

// pickRelay is registry.PickRelay, settling for a node without a broker when
// none has one.
func pickRelay(nodes []registry.Node, opts registry.RelayOptions) (registry.Node, error) {
	node, err := registry.PickRelay(nodes, opts)
	if errors.Is(err, registry.ErrNoRelay) && opts.NeedBroker {
		opts.NeedBroker = false
		node, err = registry.PickRelay(nodes, opts)
	}
	return node, err
}

// pickHops chooses the hops Private routes through to reach relay, and
// returns none, with a warning that says what is then exposed, when the
// registries cannot supply them.
//
// Carrying on without hops is deliberate. Private's first promise, that the
// peer is never told this machine's addresses, holds either way; a network
// with few operators cannot offer the second, and refusing to work at all
// would only push people back to the mode that hides nothing.
func pickHops(nodes []registry.Node, relay *registry.Node, em *emitter) []string {
	const consequence = "so the relay will see this machine's IP address. The other side still will not"
	if relay == nil {
		em.warnf("the relay is not one of the public nodes in your registries, and their hops forward "+
			"only to those, %s. Name hops of your own with --hops to change that.", consequence)
		return nil
	}
	hops, err := registry.PickHops(nodes, *relay, hopCount)
	if err != nil {
		why := "the registries do not list two hops run by different people, neither of them the relay's operator"
		if errors.Is(err, registry.ErrNoHops) {
			why = "the registries list no hops"
		}
		em.warnf("%s, %s.", why, consequence)
		return nil
	}
	return hopAddrs(hops)
}

// nodeForRelays returns the public node whose relay is one of hosts, given
// either as hostnames or as host:port.
func nodeForRelays(nodes []registry.Node, hosts []string) *registry.Node {
	for i := range nodes {
		host, _ := nodes[i].RelayHostPort()
		for _, h := range hosts {
			if strings.EqualFold(h, host) || strings.EqualFold(h, nodes[i].RelayAddr()) {
				return &nodes[i]
			}
		}
	}
	return nil
}

// nodeForBroker returns the public node whose broker is at base.
func nodeForBroker(nodes []registry.Node, base string) *registry.Node {
	norm := func(s string) string { return strings.ToLower(strings.TrimSuffix(s, "/")) }
	for i := range nodes {
		if nodes[i].Broker != "" && norm(nodes[i].Broker) == norm(base) {
			return &nodes[i]
		}
	}
	return nil
}

// announceRoute tells the person what the route hides and from whom.
func announceRoute(r *route, peer string, em *emitter) {
	msg, warn := r.describe(peer)
	if msg != "" {
		em.infof("%s", msg)
	}
	if warn != "" {
		em.warnf("%s", warn)
	}
}

// recipientNet is the route a recipient opens an invitation along. Unlike a
// sender's it is settled in two steps, because the relay is named inside the
// invitation and a link has to be fetched before it can be read.
type recipientNet struct {
	n     Network
	route *route
	nodes []registry.Node
	auto  bool
	// chainFor names the node the hops in force were chosen for, when a
	// link was fetched through them.
	chainFor string
}

// forRecipient prepares the route for opening the invitation text. If the
// invitation is a link and hops are to be chosen, they are chosen here for
// the node that serves the link, so that fetching it does not show the
// broker this machine's address.
func (n Network) forRecipient(ctx context.Context, text string, em *emitter) (*recipientNet, error) {
	auto := n.autoHops()
	r, err := newRoute(n, auto)
	if err != nil {
		return nil, err
	}
	rn := &recipientNet{n: n, route: r, auto: auto}
	// Before the link is fetched: that request is the first thing to show
	// this machine's address to anyone.
	n.warnNoHops(em)
	if !auto {
		return rn, nil
	}
	rn.nodes, err = loadNodes(ctx, n.Registries, registryClient(r), false, em.warnf)
	if err != nil {
		em.warnf("%v; continuing without hops, so the relay and the broker will see this machine's IP address", err)
		rn.auto = false
		return rn, nil
	}
	if base := linkBase(text); base != "" {
		node := nodeForBroker(rn.nodes, base)
		if node == nil {
			em.warnf("this link is not served by one of the public nodes in your registries, and their hops "+
				"forward only to those, so %s will see this machine's IP address when the link is fetched", base)
		} else if hops, err := registry.PickHops(rn.nodes, *node, hopCount); err == nil {
			r.setHops(hopAddrs(hops))
			rn.chainFor = node.Name
		} else {
			em.warnf("your registries offer no two hops, run by different people, that can reach %s, "+
				"so it will see this machine's IP address when the link is fetched", base)
		}
	}
	return rn, nil
}

// httpClient returns the client for fetching a link.
func (rn *recipientNet) httpClient() *http.Client { return rn.route.httpClient() }

// settle fixes the route now that the invitation's token is known, and
// applies it to this process. It must run before the tunnel starts.
func (rn *recipientNet) settle(token transport.Token, em *emitter) error {
	if rn.auto {
		addrs, err := transport.RelayAddrs(token)
		if err != nil {
			return err
		}
		// A link is nearly always served by the node that relays for it.
		// The hops that fetched it are then right for the relay as well,
		// and keeping them shows this machine's address to one first hop
		// where choosing again would show it to two.
		relay := nodeForRelays(rn.nodes, addrs)
		if relay == nil || relay.Name != rn.chainFor {
			rn.route.setHops(pickHops(rn.nodes, relay, em))
		}
	}
	if err := rn.route.enable(); err != nil {
		return err
	}
	announceRoute(rn.route, "sender", em)
	return nil
}

func hopAddrs(hops []registry.Node) []string {
	out := make([]string, len(hops))
	for i, h := range hops {
		out[i] = h.Hop
	}
	return out
}
