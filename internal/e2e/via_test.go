package e2e

import (
	"context"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/via"
	"github.com/kirillleventcov/catdrop/internal/via/viatest"
	"golang.org/x/net/dns/dnsmessage"
)

// relayName is the test relay's hostname. Only the resolvers these tests
// install know it: the proxy standing in for Tor, and the stand-in for the
// local resolver.
const relayName = "relay.catdrop.test"

// isRelayName reports whether a looked-up name is relayName, with or without
// a search domain appended.
func isRelayName(name string) bool {
	return name == relayName || strings.HasPrefix(name, relayName+".")
}

var loopback = netip.MustParseAddr("127.0.0.1")

// Set in the environment of the processes that the --via tests re-execute
// themselves in.
const (
	viaChild        = "CATDROP_E2E_VIA_CHILD"
	viaControlChild = "CATDROP_E2E_VIA_CONTROL_CHILD"
)

// TestViaHidesRealAddress is --via's acceptance test: with a proxy set, the
// relay must see connections only from the proxy, and the proxy, not the
// local resolver, must resolve the relay's hostname. The transfer must still
// complete across the relay.
//
// The local resolver can resolve the relay too, as a real one would, so a
// connection that skipped the proxy would reach the relay from this
// machine's own address rather than simply fail.
func TestViaHidesRealAddress(t *testing.T) {
	if os.Getenv(viaChild) == "" {
		// Both modes are process-wide and one-way, and so is the resolver
		// hook.
		runInChild(t, viaChild)
		return
	}

	lookups := recordLookups(t, map[string]netip.Addr{relayName: loopback})
	socks := viatest.NewSOCKS5(t, map[string]netip.Addr{relayName: loopback})
	if err := transport.EnableRelayOnly(); err != nil {
		t.Fatal(err)
	}
	p, err := via.Parse(socks.URL())
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.EnableVia(p.DialContext); err != nil {
		t.Fatal(err)
	}

	region, tap := tappedRelay(t, relayName)
	size, closeAll := transferThroughTap(t, region, tap)
	defer closeAll()

	// netcheck probes the relay afresh every so often, and the first
	// probes of all can come after a quick transfer has ended.
	time.Sleep(leakWatch)
	r := tap.report()
	if len(r.Sources) == 0 {
		t.Fatal("the tap saw no connection to the relay")
	}
	for _, src := range r.Sources {
		if !socks.Made(src) {
			t.Errorf("the relay was reached from %s, which is not a connection the proxy made", src)
		}
	}
	var viaProxy int
	for _, name := range socks.Resolved() {
		if name == relayName {
			viaProxy++
		}
	}
	if viaProxy == 0 {
		t.Errorf("the proxy never resolved %s; it resolved %q", relayName, socks.Resolved())
	}
	for _, name := range lookups.names() {
		if isRelayName(name) {
			t.Errorf("the local resolver was asked for %s", name)
		}
	}
	if r.ToClient < int64(size) {
		t.Errorf("only %d bytes of WireGuard data reached the client through the relay, less than the %d-byte file: "+
			"the transfer took another path", r.ToClient, size)
	}
	if !t.Failed() {
		t.Logf("%d connections reached the relay, all from the proxy; the proxy resolved %s %d times; "+
			"the local resolver was asked only for %q", len(r.Sources), relayName, viaProxy, lookups.names())
	}
}

// TestRelayReachedDirectlyWithoutVia is the control for
// TestViaHidesRealAddress. Without a proxy, the same setup must see the local
// resolver asked for the relay's name and the relay reached directly. If it
// does not, the lookup recorder has gone blind, or the relay was unreachable
// without the proxy, and TestViaHidesRealAddress passing means nothing.
func TestRelayReachedDirectlyWithoutVia(t *testing.T) {
	if os.Getenv(viaControlChild) == "" {
		runInChild(t, viaControlChild)
		return
	}

	lookups := recordLookups(t, map[string]netip.Addr{relayName: loopback})
	region, tap := tappedRelay(t, relayName)
	_, closeAll := transferThroughTap(t, region, tap)
	defer closeAll()

	r := tap.report()
	if len(r.Sources) == 0 {
		t.Fatal("the tap saw no connection to the relay")
	}
	if !slices.ContainsFunc(lookups.names(), isRelayName) {
		t.Fatalf("the local resolver was never asked for %s (asked for %q), so it cannot catch a leak",
			relayName, lookups.names())
	}
	t.Logf("the relay was reached directly from %q; the local resolver was asked for %q", r.Sources, lookups.names())
}

// lookupProbe is the name recordLookups looks up to check that it sees
// lookups.
const lookupProbe = "lookup-check.catdrop.test"

// lookupRecorder stands in for the local DNS resolver. It answers from a
// fixed table and records every name it is asked for.
type lookupRecorder struct {
	pc      net.PacketConn
	answers map[string]netip.Addr

	mu    sync.Mutex
	asked []string
}

// recordLookups points this process's resolver at a lookupRecorder. That is
// process-wide, so only a test running in a child process may call it.
func recordLookups(t *testing.T, answers map[string]netip.Addr) *lookupRecorder {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	rec := &lookupRecorder{pc: pc, answers: answers}
	go rec.serve()

	// The pure-Go resolver sends every query through Dial. The cgo one
	// would bypass it, so it is turned off.
	net.DefaultResolver.PreferGo = true
	net.DefaultResolver.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", pc.LocalAddr().String())
	}

	// A recorder that misses lookups would pass every check, so prove it
	// sees one first.
	// The trailing dot makes the name absolute. Without it, a machine with a
	// DNS search domain retries the probe under that domain when it does not
	// resolve, and those retries would be recorded as lookups of other names.
	net.DefaultResolver.LookupHost(context.Background(), lookupProbe+".")
	if !slices.Contains(rec.names(), lookupProbe) {
		t.Fatalf("the recorder did not see a lookup of %s; lookups bypass it", lookupProbe)
	}
	return rec
}

func (r *lookupRecorder) names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.asked...)
}

func (r *lookupRecorder) serve() {
	buf := make([]byte, 1500)
	for {
		n, from, err := r.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		var p dnsmessage.Parser
		h, err := p.Start(buf[:n])
		if err != nil {
			continue
		}
		q, err := p.Question()
		if err != nil {
			continue
		}
		name := strings.TrimSuffix(strings.ToLower(q.Name.String()), ".")
		r.mu.Lock()
		r.asked = append(r.asked, name)
		r.mu.Unlock()

		resp := dnsmessage.Message{
			Header: dnsmessage.Header{
				ID: h.ID, Response: true, Authoritative: true,
				RecursionDesired: h.RecursionDesired, RecursionAvailable: true,
				RCode: dnsmessage.RCodeNameError,
			},
			Questions: []dnsmessage.Question{q},
		}
		if ip, ok := r.answers[name]; ok {
			resp.RCode = dnsmessage.RCodeSuccess
			if q.Type == dnsmessage.TypeA && ip.Is4() {
				resp.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1},
					Body:   &dnsmessage.AResource{A: ip.As4()},
				}}
			}
		}
		b, err := resp.Pack()
		if err != nil {
			continue
		}
		r.pc.WriteTo(b, from)
	}
}
