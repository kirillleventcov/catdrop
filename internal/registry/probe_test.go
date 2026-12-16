package registry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeDialer struct {
	delay map[string]time.Duration // per address; absent means refuse
	block bool                     // wait for ctx instead

	mu     sync.Mutex
	active int
	peak   int
	dialed []string
	closed atomic.Int32
}

type countingConn struct {
	net.Conn
	d *fakeDialer
}

func (c countingConn) Close() error { c.d.closed.Add(1); return c.Conn.Close() }

func (d *fakeDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" {
		return nil, fmt.Errorf("network %q", network)
	}
	d.mu.Lock()
	d.active++
	d.peak = max(d.peak, d.active)
	d.dialed = append(d.dialed, addr)
	d.mu.Unlock()
	defer func() { d.mu.Lock(); d.active--; d.mu.Unlock() }()

	if d.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	delay, ok := d.delay[addr]
	if !ok {
		return nil, errors.New("connection refused")
	}
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	a, b := net.Pipe()
	b.Close()
	return countingConn{a, d}, nil
}

func TestProbe(t *testing.T) {
	nodes := testNodes()
	nodes = append(nodes, Node{Name: "broken", Relay: "not a host"})
	d := &fakeDialer{delay: map[string]time.Duration{
		"derp.alpha.example:443":  30 * time.Millisecond,
		"derp.bravo.example:8443": 5 * time.Millisecond,
		"[2001:db8::7]:443":       10 * time.Millisecond,
		// charlie refuses
	}}
	res := Probe(context.Background(), nodes, d.dial, time.Second)
	if len(res) != len(nodes) {
		t.Fatalf("%d results for %d nodes", len(res), len(nodes))
	}
	for i, r := range res {
		if r.Name != nodes[i].Name {
			t.Errorf("result %d is for %q, want %q", i, r.Name, nodes[i].Name)
		}
	}
	if res[0].Err != nil || res[0].Latency < 30*time.Millisecond {
		t.Errorf("alpha: %+v", res[0])
	}
	if res[1].Err != nil || res[1].Latency < 5*time.Millisecond || res[1].Addr != "derp.bravo.example:8443" {
		t.Errorf("bravo: %+v", res[1])
	}
	if res[2].Err == nil || res[2].Addr != "198.51.100.7:443" {
		t.Errorf("charlie: %+v", res[2])
	}
	if res[3].Err != nil || res[3].Addr != "[2001:db8::7]:443" {
		t.Errorf("delta: %+v", res[3])
	}
	if res[4].Err == nil {
		t.Errorf("broken: %+v", res[4])
	}
	if len(d.dialed) != 4 {
		t.Errorf("dialed %v; an invalid relay should not be dialed", d.dialed)
	}
	if got := d.closed.Load(); got != 3 {
		t.Errorf("closed %d connections, want 3", got)
	}

	// The results rank the near relays first.
	score := ScoreByLatency(res)
	n, err := PickRelay(nodes, RelayOptions{Rank: score, Best: 1})
	if err != nil || n.Name != "bravo" {
		t.Errorf("PickRelay by latency = %v, %v", n.Name, err)
	}
	if _, ok := score(nodes[2]); ok {
		t.Error("a failed probe scores as usable")
	}
	if _, ok := score(Node{Name: "unprobed"}); ok {
		t.Error("an unprobed node scores as usable")
	}
}

func TestProbeBoundsConcurrencyAndTime(t *testing.T) {
	var nodes []Node
	d := &fakeDialer{delay: map[string]time.Duration{}}
	for i := range 50 {
		n := Node{Name: fmt.Sprintf("n%d", i), Relay: fmt.Sprintf("r%d.example", i)}
		nodes = append(nodes, n)
		d.delay[n.RelayAddr()] = 10 * time.Millisecond
	}
	res := Probe(context.Background(), nodes, d.dial, time.Second)
	for _, r := range res {
		if r.Err != nil {
			t.Fatalf("%s: %v", r.Name, r.Err)
		}
	}
	if d.peak > probeParallel || d.peak < 2 {
		t.Errorf("peak concurrency %d, want 2..%d", d.peak, probeParallel)
	}

	// A relay that never answers is cut off at the timeout.
	blocked := &fakeDialer{block: true}
	start := time.Now()
	res = Probe(context.Background(), nodes[:3], blocked.dial, 50*time.Millisecond)
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("took %v", el)
	}
	for _, r := range res {
		if !errors.Is(r.Err, context.DeadlineExceeded) {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
	}

	// A cancelled context ends every probe.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res = Probe(ctx, nodes, (&fakeDialer{block: true}).dial, time.Minute)
	for _, r := range res {
		if !errors.Is(r.Err, context.Canceled) {
			t.Fatalf("%s: %v", r.Name, r.Err)
		}
	}
}
