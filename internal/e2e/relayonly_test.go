package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// leakWatch is how long a relay-only session stays up after its transfer
// while the tap keeps reading.
//
// Addresses are not only sent at connect time: tailcat re-advertises
// whenever the endpoint list changes, and in the default mode the first
// addresses arrive only once a netcheck report is in, about 5s after start
// (netcheck.ReportTimeout). A port mapping that completes afterwards (up to
// 5s) triggers another report, so this covers three such rounds; the setup
// and transfer before the wait are the margin. Periodic re-STUNs after that
// repeat the same determination.
const leakWatch = 15 * time.Second

// relayOnlyChild is set in the environment of the process that
// TestRelayOnlyHidesAddresses re-executes itself in.
const relayOnlyChild = "CATDROP_E2E_RELAY_ONLY_CHILD"

// TestRelayOnlyHidesAddresses is relay-only mode's acceptance test: with it
// on, the tap between the peers and the relay must see no address of either
// peer delivered to the other, and the transfer must still complete, with its
// bytes crossing the relay.
//
// It checks the relayed traffic itself, not the configuration, because the
// mode rests on debug knobs with no stability promise.
func TestRelayOnlyHidesAddresses(t *testing.T) {
	if os.Getenv(relayOnlyChild) == "" {
		// Relay-only mode is process-wide and one-way, and every other test
		// here runs in the default mode, so the check itself runs in a fresh
		// copy of this test binary.
		t.Parallel()
		cmd := exec.Command(os.Args[0], "-test.run=^TestRelayOnlyHidesAddresses$", "-test.v", "-test.count=1")
		cmd.Env = append(os.Environ(), relayOnlyChild+"=1")
		out, err := cmd.CombinedOutput()
		t.Logf("relay-only process:\n%s", out)
		if err != nil {
			t.Fatalf("relay-only process failed: %v", err)
		}
		if !strings.Contains(string(out), "--- PASS: TestRelayOnlyHidesAddresses") {
			t.Fatal("the relay-only process did not run the test")
		}
		return
	}

	if err := transport.EnableRelayOnly(); err != nil {
		t.Fatal(err)
	}
	tap, size, closeAll := transferThroughTap(t)
	defer closeAll()

	time.Sleep(leakWatch)
	r := tap.report()
	for _, a := range r.Addrs {
		t.Errorf("a peer was sent an address: %s", a)
	}
	for _, o := range r.Odd {
		t.Errorf("the tap could not classify %s; it could carry an address", o)
	}
	if r.Unread > 0 {
		t.Errorf("%d disco messages could not be opened; any of them could carry an address", r.Unread)
	}
	if !r.MeowMatch {
		t.Error("no meow ping announced the disco key the tap holds, so it cannot vouch for what the peers were sent")
	}
	if r.ToClient < int64(size) {
		t.Errorf("only %d bytes of WireGuard data reached the client through the relay, less than the %d-byte file: "+
			"the transfer took another path", r.ToClient, size)
	}
	t.Logf("relayed %d bytes to the client and %d to the server; read %d disco messages",
		r.ToClient, r.ToServer, r.Opened)
}

// TestAddressesReachPeerByDefault is the tap's control. Without relay-only
// mode a peer IS sent the other's addresses, and the tap must see them. If
// this fails, the tap has gone blind, and TestRelayOnlyHidesAddresses passing
// means nothing.
func TestAddressesReachPeerByDefault(t *testing.T) {
	t.Parallel()
	start := time.Now()
	tap, _, closeAll := transferThroughTap(t)
	defer closeAll()

	deadline := time.Now().Add(leakWatch)
	for {
		r := tap.report()
		if len(r.Addrs) > 0 {
			if !r.MeowMatch {
				t.Error("no meow ping announced the disco key the tap holds")
			}
			t.Logf("after %v the tap had seen: %s", time.Since(start).Round(time.Millisecond),
				strings.Join(r.Addrs, "; "))
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tap saw no address in the default mode (read %d disco messages, %d unread, odd: %q); "+
				"it cannot detect a leak", r.Opened, r.Unread, r.Odd)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// transferThroughTap downloads a multi-chunk file through a tapped relay and
// checks it arrived intact. It returns the tap, the file's size, and a func
// that closes the session, which callers defer so the tunnel stays up while
// they keep watching.
func transferThroughTap(t *testing.T) (*relayTap, int, func()) {
	t.Helper()
	region, tap := tappedRelay(t)

	p := randFile(t, t.TempDir(), "f.bin", wire.ChunkSize*2+4096)
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	m, srcs, err := dropfs.BuildManifest([]string{p})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, Lock: true})

	id := transport.NewClientIdentity()
	tap.watch(t, id)
	sc, closeAll := h.dialAs(t, id)

	got, err := sc.Manifest()
	if err != nil {
		closeAll()
		t.Fatalf("Manifest: %v", err)
	}
	final, err := sc.Download(context.Background(), got, 0, t.TempDir())
	if err != nil {
		closeAll()
		t.Fatalf("Download: %v", err)
	}
	b, err := os.ReadFile(final)
	if err != nil {
		closeAll()
		t.Fatal(err)
	}
	if !bytes.Equal(b, want) {
		closeAll()
		t.Fatal("the downloaded file does not match the original")
	}
	return tap, len(want), closeAll
}
