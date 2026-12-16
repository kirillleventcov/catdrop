package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/hop/hoptest"
	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
	"tailscale.com/net/netcheck"
	"tailscale.com/syncs"
	"tailscale.com/tailcfg"
)

// Set in the environment of the processes TestHopsSeeOnlyNeighbours runs
// in. The sender's process also runs the relay and all four hops, and starts
// the recipient's, whose variable holds its orders.
const (
	hopsSenderChild    = "CATDROP_E2E_HOPS_SENDER"
	hopsRecipientChild = "CATDROP_E2E_HOPS_RECIPIENT"
)

// everyName answers every name in TestHopsSeeOnlyNeighbours. Each side's
// local resolver knows them all, as a real one would, so a connection that
// skipped a hop would reach its target from the wrong address, and be
// caught, rather than simply fail.
var everyName = map[string]netip.Addr{
	"a1.test": loopback, "a2.test": loopback, "b1.test": loopback, "b2.test": loopback, relayName: loopback,
}

// recipientOrders is what the sender's process tells the recipient's.
type recipientOrders struct {
	Token  transport.Token
	Secret [wire.SecretSize]byte
	// Key is the recipient's identity. The tap needs it to tell which
	// relayed bytes are the download.
	Key string
	// Hops is the recipient's chain, and CA the hops' certificate authority.
	Hops []string
	CA   []byte
	// File is the file on offer, to compare the download with.
	File string
	// Report is where the recipient writes its recipientReport.
	Report string
}

// recipientReport is what the recipient's process tells the sender's.
type recipientReport struct {
	// Locals is the recipient's end of every connection to its first hop.
	Locals map[string]bool
}

// TestHopsSeeOnlyNeighbours is --hops' acceptance test. Sender and recipient
// each reach the relay through two hops of their own, and each hop's log,
// like the relay's, must show only its two neighbours:
//
//	sender → a1 → a2 → relay ← b2 ← b1 ← recipient
//
// Everything runs on loopback, so machines are told apart by ip:port: each
// hop records where every connection came from and its own end of every
// onward one. A hop can resolve only the next name, and each side's local
// resolver, though it knows every name, must be asked only for its first
// hop: a2 is resolved only at a1, and the relay only at a2 and b2.
//
// The two sides run in separate processes. Pointing the relay connection at
// a chain is process-wide, as with --via, and the only thing the hook that
// does it is told about a connection is the relay's URL, which both sides
// share. That is also how they run for real.
func TestHopsSeeOnlyNeighbours(t *testing.T) {
	if o := os.Getenv(hopsRecipientChild); o != "" {
		runHopsRecipient(t, o)
		return
	}
	if os.Getenv(hopsSenderChild) == "" {
		runInChild(t, hopsSenderChild)
		return
	}

	probeLikeShippedBinaries(t)
	lookups := recordLookups(t, everyName)
	region, tap := tappedRelay(t, relayName)
	relayAddr := tap.ln.Addr().String()
	_, relayPort, _ := net.SplitHostPort(relayAddr)
	relay := net.JoinHostPort(relayName, relayPort)

	ca := hoptest.NewCA(t)
	a2 := hoptest.Start(t, ca, "a2.test", relay, loopback)
	a1 := hoptest.Start(t, ca, "a1.test", a2.Target, loopback)
	b2 := hoptest.Start(t, ca, "b2.test", relay, loopback)
	b1 := hoptest.Start(t, ca, "b1.test", b2.Target, loopback)

	// The sender reaches a1 with the local resolver, as catdrop send does.
	sender := &hoptest.Recorder{}
	chain := &hop.Chain{Hops: []string{a1.Target, a2.Target}, Dial: sender.DialContext, RootCAs: ca.Pool()}
	if err := transport.EnableRelayOnly(); err != nil {
		t.Fatal(err)
	}
	if err := transport.EnableVia(chain.DialContext); err != nil {
		t.Fatal(err)
	}

	p := randFile(t, t.TempDir(), "f.bin", wire.ChunkSize*2+4096)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})

	id := transport.NewClientIdentity()
	tap.watch(t, id)
	key, err := id.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "report.json")
	orders, err := json.Marshal(recipientOrders{
		Token:  h.lis.Token(),
		Secret: h.secret,
		Key:    string(key),
		Hops:   []string{b1.Target, b2.Target},
		CA:     ca.PEM(),
		File:   p,
		Report: report,
	})
	if err != nil {
		t.Fatal(err)
	}
	runChild(t, hopsRecipientChild+"="+string(orders))
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var rep recipientReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}

	a1.CheckNeighbours(t, sender.Locals(), a2.Target, a2.Addr)
	a2.CheckNeighbours(t, a1.Locals(), relay, relayAddr)
	b1.CheckNeighbours(t, rep.Locals, b2.Target, b2.Addr)
	b2.CheckNeighbours(t, b1.Locals(), relay, relayAddr)

	r := tap.report()
	var fromA2, fromB2 int
	for _, src := range r.Sources {
		switch {
		case a2.Locals()[src]:
			fromA2++
		case b2.Locals()[src]:
			fromB2++
		default:
			t.Errorf("the relay was reached from %s, which is neither a2 nor b2", src)
		}
	}
	if fromA2 == 0 || fromB2 == 0 {
		t.Errorf("the relay was reached %d times from a2 and %d times from b2; want both sides", fromA2, fromB2)
	}
	if st, err := os.Stat(p); err == nil && r.ToClient < st.Size() {
		t.Errorf("only %d bytes of WireGuard data reached the recipient through the relay, less than the %d-byte file: "+
			"the transfer took another path", r.ToClient, st.Size())
	}
	checkOnlyLookedUp(t, lookups, "a1.test")
	if !t.Failed() {
		t.Logf("the relay was reached %d times from a2 and %d times from b2; a1, a2, b1 and b2 logged %d, %d, %d and %d "+
			"connections, each from and to its neighbours only", fromA2, fromB2,
			len(a1.Events()), len(a2.Events()), len(b1.Events()), len(b2.Events()))
	}
}

// runHopsRecipient is the recipient's side of TestHopsSeeOnlyNeighbours: it
// downloads the file through its own hops, stays connected while netcheck
// probes the relay again, and reports where it connected from.
func runHopsRecipient(t *testing.T, raw string) {
	var o recipientOrders
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		t.Fatal(err)
	}
	first, _, err := net.SplitHostPort(o.Hops[0])
	if err != nil {
		t.Fatal(err)
	}
	probeLikeShippedBinaries(t)
	lookups := recordLookups(t, everyName)
	roots, err := hoptest.PoolFromPEM(o.CA)
	if err != nil {
		t.Fatal(err)
	}
	rec := &hoptest.Recorder{}
	chain := &hop.Chain{Hops: o.Hops, Dial: rec.DialContext, RootCAs: roots}
	if err := transport.EnableRelayOnly(); err != nil {
		t.Fatal(err)
	}
	if err := transport.EnableVia(chain.DialContext); err != nil {
		t.Fatal(err)
	}

	id := &transport.ClientIdentity{}
	if err := id.UnmarshalText([]byte(o.Key)); err != nil {
		t.Fatal(err)
	}
	sc, closeAll, err := dialToken(t, o.Token, o.Secret, id)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	m, err := sc.Manifest()
	if err != nil {
		closeAll()
		t.Fatalf("Manifest: %v", err)
	}
	final, err := sc.Download(context.Background(), m, 0, t.TempDir())
	if err != nil {
		closeAll()
		t.Fatalf("Download: %v", err)
	}
	got, err := os.ReadFile(final)
	if err != nil {
		closeAll()
		t.Fatal(err)
	}
	want, err := os.ReadFile(o.File)
	if err != nil || !bytes.Equal(got, want) {
		closeAll()
		t.Fatalf("the downloaded file does not match the original (%v)", err)
	}

	// netcheck probes the relay afresh every so often, and the first
	// probes of all can come after a quick transfer has ended.
	time.Sleep(leakWatch)
	closeAll()
	checkOnlyLookedUp(t, lookups, first)

	b, err := json.Marshal(recipientReport{Locals: rec.Locals()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(o.Report, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// probeLikeShippedBinaries stops netcheck from probing for captive portals,
// which catdrop never does.
//
// This test binary links Tailscale's captive-portal detection, through
// tstest/integration, and the commands do not ("go list -deps ./cmd/catdrop"
// has no tailscale.com/feature/captiveportal). The detection looks up
// Tailscale's own servers with the local resolver and fetches a page from
// them directly, which would fail checkOnlyLookedUp for a reason no shipped
// binary shares.
func probeLikeShippedBinaries(t *testing.T) {
	netcheck.HookStartCaptivePortalDetection.SetForTest(
		func(context.Context, *netcheck.Client, *tailcfg.DERPMap, int, func(bool)) (<-chan struct{}, func()) {
			return syncs.ClosedChan(), func() {}
		})
}

// checkOnlyLookedUp fails unless the local resolver was asked for name and
// for nothing else but recordLookups' own probe.
func checkOnlyLookedUp(t *testing.T, lookups *lookupRecorder, name string) {
	t.Helper()
	var asked bool
	for _, n := range lookups.names() {
		switch n {
		case name:
			asked = true
		case lookupProbe:
		default:
			t.Errorf("the local resolver was asked for %s", n)
		}
	}
	if !asked {
		t.Errorf("the local resolver was never asked for %s, so the first hop was reached some other way", name)
	}
}
