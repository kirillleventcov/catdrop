package registry

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// DefaultProbeTimeout bounds each probe when Probe is given no timeout.
const DefaultProbeTimeout = 3 * time.Second

// probeParallel bounds the connections Probe has open at once, so a long
// list does not open thousands of sockets in one burst.
const probeParallel = 16

// ProbeResult is how one node's relay answered a probe.
type ProbeResult struct {
	Name    string        // the node's name
	Addr    string        // the relay host:port dialed
	Latency time.Duration // the TCP connect time, if Err is nil
	Err     error
}

// Probe measures, concurrently, how long a TCP connection to each node's
// relay takes to open, and closes it at once without sending anything. The
// results are in the order of nodes. Use them to drop dead relays and
// prefer near ones, for instance through ScoreByLatency.
//
// dial opens the connections; nil means a plain net.Dialer. A probe made
// directly tells every relay in the list this machine's address and that it
// runs catdrop, which is exactly what --via and --hops exist to hide: a
// client in that mode must pass a dial that goes through its proxy or chain
// (and then measures that path, which is the one it will use), or not probe.
func Probe(ctx context.Context, nodes []Node, dial func(ctx context.Context, network, addr string) (net.Conn, error), timeout time.Duration) []ProbeResult {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	out := make([]ProbeResult, len(nodes))
	sem := make(chan struct{}, probeParallel)
	var wg sync.WaitGroup
	for i, n := range nodes {
		out[i] = ProbeResult{Name: n.Name, Addr: n.RelayAddr()}
		if out[i].Addr == "" {
			out[i].Err = errors.New("registry: node has no valid relay address")
			continue
		}
		wg.Add(1)
		go func(r *ProbeResult) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				r.Err = ctx.Err()
				return
			}
			defer func() { <-sem }()
			pctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			start := time.Now()
			c, err := dial(pctx, "tcp", r.Addr)
			if err != nil {
				r.Err = err
				return
			}
			r.Latency = time.Since(start)
			c.Close()
		}(&out[i])
	}
	wg.Wait()
	return out
}

// ScoreByLatency turns probe results into a RelayOptions.Rank: a node's
// score is its latency in seconds, and a node that failed or was not probed
// is not usable.
func ScoreByLatency(results []ProbeResult) func(Node) (float64, bool) {
	lat := make(map[string]time.Duration, len(results))
	for _, r := range results {
		if r.Err == nil {
			lat[r.Name] = r.Latency
		}
	}
	return func(n Node) (float64, bool) {
		d, ok := lat[n.Name]
		return d.Seconds(), ok
	}
}
