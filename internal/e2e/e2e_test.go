// Package e2e exercises catdrop end to end over a real tailcat tunnel and a
// locally-run DERP relay: manifest, chunked transfer, directory trees,
// resume, recipient limits and the allowlist lock, server events, and the
// receive path.
//
// It lives in its own package because it needs both internal/transport and
// internal/session, and session imports transport.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
	"tailscale.com/tstest/integration"
	"tailscale.com/types/logger"
)

const testPort = 8080

// relayRegion starts a local DERP+STUN server and returns its region as JSON.
func relayRegion(t *testing.T) []byte {
	t.Helper()
	dm := integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1")
	reg := dm.Regions[1]
	if reg == nil {
		t.Fatal("no region 1 in the test DERP map")
	}
	b, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testLogf(t *testing.T) func(string, ...any) {
	return func(format string, args ...any) {
		t.Helper()
		if !t.Failed() {
			t.Logf(format, args...)
		}
	}
}

// randFile writes n random bytes to a new file in dir and returns its path.
func randFile(t *testing.T, dir, name string, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// harness is a running catdrop send equivalent plus everything needed to dial it.
type harness struct {
	lis    transport.Listener
	srv    *session.Server
	secret [wire.SecretSize]byte
	cancel context.CancelFunc
	done   chan struct{}
}

func startServer(t *testing.T, region []byte, cfg session.ServerConfig) *harness {
	t.Helper()

	id, err := transport.NewIdentityFromRegionJSON(region)
	if err != nil {
		t.Fatalf("NewIdentityFromRegionJSON: %v", err)
	}
	lis, err := transport.Listen(transport.ListenOptions{
		Identity: id,
		Port:     testPort,
		Logf:     testLogf(t),
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}

	var secret [wire.SecretSize]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	cfg.Listener = lis
	cfg.Secret = secret
	cfg.Logf = testLogf(t)

	srv, err := session.NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{lis: lis, srv: srv, secret: secret, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(h.done)
		srv.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		lis.Close()
	})
	return h
}

// dial brings up a client and completes the session handshake.
func (h *harness) dial(t *testing.T, ephemeral bool) (*session.Client, func()) {
	t.Helper()
	var id *transport.ClientIdentity
	if !ephemeral {
		id = transport.NewClientIdentity()
	}
	return h.dialAs(t, id)
}

func (h *harness) dialAs(t *testing.T, id *transport.ClientIdentity) (*session.Client, func()) {
	t.Helper()
	sc, closeAll, err := h.tryDialAs(t, id)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return sc, closeAll
}

// tryDialAs is dialAs without the fatal, for tests that expect a refusal.
func (h *harness) tryDialAs(t *testing.T, id *transport.ClientIdentity) (*session.Client, func(), error) {
	t.Helper()
	return dialToken(t, h.lis.Token(), h.secret, id)
}

// dialToken is tryDialAs for a server in another process, known only by its
// token and session secret.
func dialToken(t *testing.T, token transport.Token, secret [wire.SecretSize]byte,
	id *transport.ClientIdentity) (*session.Client, func(), error) {
	t.Helper()
	cl, err := transport.NewClient(transport.ClientOptions{
		Token:    token,
		Identity: id,
		Logf:     testLogf(t),
	})
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	conn, err := cl.Dial(ctx, testPort)
	if err != nil {
		cl.Close()
		return nil, nil, err
	}
	var pk transport.PeerKey
	if id != nil {
		pk = id.PeerKey()
	}
	sc, err := session.NewClient(session.ClientConfig{
		Conn:    conn,
		Secret:  secret,
		PeerKey: pk,
		Logf:    testLogf(t),
	})
	if err != nil {
		conn.Close()
		cl.Close()
		return nil, nil, err
	}
	return sc, func() { sc.Close(); cl.Close() }, nil
}

// TestSendReceive is the whole happy path: build a manifest, serve it, fetch
// it over the tunnel, and get identical bytes back.
func TestSendReceive(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	srcDir := t.TempDir()

	// Deliberately spans several chunks and does not end on a boundary, so
	// the final short chunk is exercised.
	want := make(map[string][]byte)
	var paths []string
	for name, size := range map[string]int{
		"small.bin": 1234,
		"multi.bin": wire.ChunkSize*2 + 4096,
		"empty.bin": 0,
	} {
		p := randFile(t, srcDir, name, size)
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		want[name] = b
		paths = append(paths, p)
	}

	m, srcs, err := dropfs.BuildManifest(paths, dropfs.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildManifest: %v", err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})

	sc, closeAll := h.dial(t, false)
	defer closeAll()

	got, err := sc.Manifest()
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if len(got.Files) != len(paths) {
		t.Fatalf("manifest has %d files, want %d", len(got.Files), len(paths))
	}

	outDir := t.TempDir()
	for i := range got.Files {
		final, err := sc.Download(context.Background(), got, i, outDir)
		if err != nil {
			t.Fatalf("Download(%d): %v", i, err)
		}
		b, err := os.ReadFile(final)
		if err != nil {
			t.Fatal(err)
		}
		name := got.Files[i].Name
		if !bytes.Equal(b, want[name]) {
			t.Errorf("%s: got %d bytes, want %d, contents differ", name, len(b), len(want[name]))
		}
	}

	if !h.srv.TransportLocked() {
		t.Error("server did not engage the transport allowlist lock; " +
			"the invitation is only bound at the application layer")
	}
}

// TestResume drops the connection mid-transfer and reconnects, confirming the
// second attempt only fetches what is missing.
func TestResume(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	srcDir := t.TempDir()
	p := randFile(t, srcDir, "big.bin", wire.ChunkSize*4)
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}

	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs})

	outDir := t.TempDir()

	// First pass: write two of the four chunks straight into the .part file,
	// standing in for a transfer that died halfway.
	part, err := dropfs.OpenPart(outDir, &m.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		off, n := m.Files[0].ChunkRange(i)
		if err := part.WriteChunk(i, want[off:off+n]); err != nil {
			t.Fatal(err)
		}
	}
	if err := part.Sync(); err != nil {
		t.Fatal(err)
	}
	part.Close()

	// Second pass: a fresh session should see the existing chunks and fetch
	// only the rest.
	sc, closeAll := h.dial(t, false)
	defer closeAll()

	got, err := sc.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := dropfs.OpenPart(outDir, &got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if n := len(reopened.Missing()); n != 2 {
		t.Errorf("after resume, %d chunks missing, want 2", n)
	}
	reopened.Close()

	final, err := sc.Download(context.Background(), got, 0, outDir)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	b, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b, want) {
		t.Error("resumed file does not match the original")
	}
}

// TestWrongSecretRejected confirms a bad secret gets an error and no manifest.
func TestWrongSecretRejected(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	srcDir := t.TempDir()
	p := randFile(t, srcDir, "f.bin", 512)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs})

	cl, err := transport.NewClient(transport.ClientOptions{Token: h.lis.Token(), Logf: testLogf(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	conn, err := cl.Dial(ctx, testPort)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	var wrong [wire.SecretSize]byte // all zeros, not the server's secret
	if _, err := session.NewClient(session.ClientConfig{
		Conn:   conn,
		Secret: wrong,
		Logf:   testLogf(t),
	}); err == nil {
		t.Fatal("a wrong session secret was accepted")
	}
}

// TestReceiveMode exercises the PUT path.
func TestReceiveMode(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	outDir := t.TempDir()
	h := startServer(t, region, session.ServerConfig{
		Manifest: dropfs.ReceiveManifest(),
		OutDir:   outDir,
	})

	srcDir := t.TempDir()
	p := randFile(t, srcDir, "upload.bin", wire.ChunkSize+77)
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}

	sc, closeAll := h.dial(t, false)
	defer closeAll()

	m, err := sc.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if m.Mode != wire.ModeReceive {
		t.Fatalf("manifest mode is %q, want %q", m.Mode, wire.ModeReceive)
	}
	if err := sc.Upload(context.Background(), p, ""); err != nil {
		t.Fatalf("Upload: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(outDir, "upload.bin"))
	if err != nil {
		t.Fatalf("uploaded file not found: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Error("uploaded file does not match the original")
	}
}

// TestSecondPeerDroppedAfterLock checks the allowlist lock end to end: once
// the allowlist is locked, a second peer holding a valid secret must be
// dropped at the transport -- a dial timeout, not an ERR frame and not a RST.
func TestSecondPeerDroppedAfterLock(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	srcDir := t.TempDir()
	p := randFile(t, srcDir, "f.bin", 4096)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})

	first, closeFirst := h.dial(t, false)
	defer closeFirst()
	if _, err := first.Manifest(); err != nil {
		t.Fatalf("first client: %v", err)
	}
	if !h.srv.TransportLocked() {
		t.Fatal("the transport lock did not engage, so this test cannot check it")
	}

	// A second client with a different identity, holding the same valid
	// secret. It must never reach the session layer at all.
	cl, err := transport.NewClient(transport.ClientOptions{
		Token:    h.lis.Token(),
		Identity: transport.NewClientIdentity(),
		Logf:     testLogf(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conn, err := cl.Dial(ctx, testPort)
	if err == nil {
		conn.Close()
		t.Fatal("a second peer connected after the allowlist was locked")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		// A refusal that is not a timeout would mean the peer learned the
		// server exists, which is exactly what the transport lock prevents.
		t.Logf("second peer failed with: %v", err)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return
		}
		t.Errorf("second peer got %v; want a timeout, so it cannot tell a locked server from no server", err)
	}
}

// TestFallbackPinWhenPeerSendsNoIdentity covers the degraded path: when the transport lock cannot engage, the invitation is
// still bound to one peer, but only inside the tunnel.
//
// A second peer then gets an explicit rejection rather than silence, which is
// exactly the weaker outcome: it can tell a server is
// there, and it has already completed the handshake by the time it finds out.
func TestFallbackPinWhenPeerSendsNoIdentity(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	srcDir := t.TempDir()
	p := randFile(t, srcDir, "f.bin", 4096)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})

	// dialAs(nil) means an ephemeral identity and a HELLO carrying no
	// identity at all, so the server has nothing to allowlist.
	first, closeFirst := h.dialAs(t, nil)
	defer closeFirst()
	if _, err := first.Manifest(); err != nil {
		t.Fatalf("first client: %v", err)
	}
	if h.srv.TransportLocked() {
		t.Fatal("the transport lock engaged without an identity; this test is not exercising the fallback")
	}

	// A second peer with the same valid secret must still be refused -- but at
	// the session layer, so unlike the transport lock it gets a reply and
	// therefore learns a server is there.
	second, closeSecond, err := h.tryDialAs(t, nil)
	if err == nil {
		closeSecond()
		t.Fatal("a second peer completed the session handshake after the application-level pin")
	}
	_ = second
	if !strings.Contains(err.Error(), "rejected this invitation") {
		t.Errorf("second peer got %v; want an explicit rejection", err)
	}
	t.Logf("second peer was told: %v (the transport lock would have been silent)", err)
}

// TestDrainWaitsForPeerAck covers the guarantee a clean sender exit relies on:
// once the recipient has closed and acknowledged, Drain returns promptly, so
// a sender exiting after a completed transfer does not sit out its timeout.
func TestDrainWaitsForPeerAck(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	srcDir := t.TempDir()
	p := randFile(t, srcDir, "f.bin", wire.ChunkSize)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs})

	sc, closeAll := h.dial(t, false)
	got, err := sc.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	if _, err := sc.Download(context.Background(), got, 0, outDir); err != nil {
		t.Fatal(err)
	}
	closeAll()

	h.cancel()
	dctx, dcancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer dcancel()

	start := time.Now()
	if err := h.lis.Drain(dctx); err != nil {
		t.Fatalf("Drain after the recipient closed: %v", err)
	}
	t.Logf("Drain returned in %v", time.Since(start))
}

// TestDrainTurnsNewcomersAway is a recipient whose connection dropped, and who
// makes it again just as the sender is stopping. It has to be closed on, not
// served for a few seconds more and then left waiting.
func TestDrainTurnsNewcomersAway(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	p := randFile(t, t.TempDir(), "f.bin", wire.ChunkSize)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs})
	id := transport.NewClientIdentity()
	_, closeAll := h.dialAs(t, id)
	closeAll()

	dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dcancel()
	h.lis.Drain(dctx)
	// The sender's process goes on for as long as Drain waits, so the tunnel
	// is still there to be reached.
	_, closeAll, err = h.tryDialAs(t, id)
	if err == nil {
		closeAll()
		t.Fatal("a sender that is stopping took a new connection")
	}
	if !session.HungUp(err) {
		t.Errorf("the recipient saw %v, want the other side hanging up", err)
	}
}

// TestRecipientSeesErrorNotHangWhenSenderExits is the other half of the
// sender-exit guarantee: when the sender goes away mid-session, the recipient
// must find out, rather than blocking forever on an EOF that never arrives.
func TestRecipientSeesErrorNotHangWhenSenderExits(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	srcDir := t.TempDir()
	p := randFile(t, srcDir, "f.bin", wire.ChunkSize)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs})

	sc, closeAll := h.dial(t, false)
	defer closeAll()
	if _, err := sc.Manifest(); err != nil {
		t.Fatal(err)
	}

	// The sender exits: stop serving, drain what it can, then close.
	h.cancel()
	dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
	h.lis.Drain(dctx)
	dcancel()
	h.lis.Close()

	done := make(chan error, 1)
	go func() {
		_, err := sc.Manifest()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a request succeeded after the sender shut down")
		} else {
			t.Logf("recipient saw: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Error("the recipient hung after the sender exited instead of seeing an error")
	}
}

// eventLog records a server's events for later assertions.
type eventLog struct {
	mu  sync.Mutex
	evs []session.ServerEvent
}

func (l *eventLog) add(ev session.ServerEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.evs = append(l.evs, ev)
}

func (l *eventLog) of(kind session.EventKind, peer transport.PeerID) []session.ServerEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []session.ServerEvent
	for _, ev := range l.evs {
		if ev.Kind == kind && (peer == "*" || ev.Peer == peer) {
			out = append(out, ev)
		}
	}
	return out
}

// waitFor waits until n events of kind have arrived for peer ("*" for any),
// and fails unless exactly n have. Events about a connection's end arrive
// after the client has already returned.
func (l *eventLog) waitFor(t *testing.T, kind session.EventKind, peer transport.PeerID, n int) []session.ServerEvent {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := l.of(kind, peer)
		if len(got) >= n || time.Now().After(deadline) {
			if len(got) != n {
				t.Fatalf("%v events for %q: got %d, want %d", kind, peer, len(got), n)
			}
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// downloadAll fetches every file in the session's manifest into dir and
// checks each against the source it was built from.
func downloadAll(t *testing.T, sc *session.Client, srcs []dropfs.Source, dir string) {
	t.Helper()
	m, err := sc.Manifest()
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	for i := range m.Files {
		final, err := sc.Download(context.Background(), m, i, dir)
		if err != nil {
			t.Fatalf("Download(%s): %v", m.Files[i].Name, err)
		}
		if want := filepath.Join(dir, filepath.FromSlash(m.Files[i].Name)); final != want {
			t.Errorf("%s landed at %s, want %s", m.Files[i].Name, final, want)
		}
		sameBytes(t, srcs[i].Path, final)
	}
	// As a recipient with everything does: the sender has no other way to
	// know it.
	if err := sc.Done(); err != nil {
		t.Fatalf("Done: %v", err)
	}
}

func sameBytes(t *testing.T, want, got string) {
	t.Helper()
	a, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Errorf("%s: got %d bytes, want %d, contents differ", got, len(b), len(a))
	}
}

// TestDirectoryTree sends a directory with nested sub-directories, an empty
// file and a multi-chunk one, interrupts the multi-chunk file partway, and
// resumes it on a new connection.
func TestDirectoryTree(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	tree := filepath.Join(t.TempDir(), "album")
	for _, f := range []struct {
		name string
		size int
	}{
		{"cover.jpg", 2000},
		{"2024/june/big.bin", wire.ChunkSize*3 + 4096},
		{"2024/june/notes.txt", 17},
		{"2024/empty.bin", 0},
		{"raw/a/b/c/deep.bin", 99},
	} {
		dir := filepath.Join(tree, filepath.Dir(filepath.FromSlash(f.name)))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		randFile(t, dir, filepath.Base(f.name), f.size)
	}

	m, srcs, err := dropfs.BuildManifest([]string{tree}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})
	id := transport.NewClientIdentity()
	outDir := t.TempDir()

	// First connection: interrupt the multi-chunk file after its first chunk.
	sc, closeAll := h.dialAs(t, id)
	got, err := sc.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	big := -1
	for i, f := range got.Files {
		if f.Name == "album/2024/june/big.bin" {
			big = i
		}
	}
	if big < 0 {
		t.Fatalf("the nested file is missing from the manifest: %+v", got.Files)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sc.SetProgress(func(_ string, done, _ uint64) {
		if done >= wire.ChunkSize {
			cancel()
		}
	})
	if _, err := sc.Download(ctx, got, big, outDir); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted Download returned %v, want context.Canceled", err)
	}
	closeAll()

	part, err := dropfs.OpenPart(outDir, &got.Files[big])
	if err != nil {
		t.Fatal(err)
	}
	missing := len(part.Missing())
	part.Close()
	if missing == 0 || missing == got.Files[big].NumChunks() {
		t.Fatalf("after the interrupt %d of %d chunks are missing; want a partial file",
			missing, got.Files[big].NumChunks())
	}
	if _, err := os.Stat(filepath.Join(outDir, "album", "2024", "june", "big.bin"+dropfs.PartSuffix)); err != nil {
		t.Errorf("the .part file is not beside its final path: %v", err)
	}

	// Second connection, same recipient: everything arrives, the nested file
	// resumed rather than restarted.
	sc, closeAll = h.dialAs(t, id)
	defer closeAll()
	var resumedFrom, fetched uint64
	seen := false
	sc.SetProgress(func(name string, done, _ uint64) {
		if name == "album/2024/june/big.bin" {
			if !seen {
				resumedFrom, seen = done, true
			}
			fetched = done
		}
	})
	downloadAll(t, sc, srcs, outDir)
	if resumedFrom < wire.ChunkSize {
		t.Errorf("the nested file restarted from %d bytes instead of resuming", resumedFrom)
	}
	if fetched != got.Files[big].Size {
		t.Errorf("progress for the resumed file ended at %d, want %d", fetched, got.Files[big].Size)
	}
	if entries, _ := os.ReadDir(filepath.Join(outDir, "album", "2024", "june")); len(entries) != 2 {
		t.Errorf("album/2024/june holds %d entries after the resume, want exactly the 2 files", len(entries))
	}
}

// TestRecipientsTwo binds an invitation to its first two recipients: both
// download, a third is dropped at the handshake, and one of the first two
// can still come back.
func TestRecipientsTwo(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	p := randFile(t, t.TempDir(), "f.bin", wire.ChunkSize*2+512)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	events := &eventLog{}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, Recipients: 2, OnEvent: events.add})

	idA, idB := transport.NewClientIdentity(), transport.NewClientIdentity()
	sc, closeA := h.dialAs(t, idA)
	peerA := events.waitFor(t, session.PeerAdmitted, "*", 1)[0].Peer
	downloadAll(t, sc, srcs, t.TempDir())
	closeA()
	if h.srv.TransportLocked() {
		t.Fatal("the transport locked after the first of two recipients")
	}

	sc, closeB := h.dialAs(t, idB)
	downloadAll(t, sc, srcs, t.TempDir())
	closeB()
	if !h.srv.TransportLocked() {
		t.Fatal("the transport lock did not engage after the second recipient, so this test cannot check it")
	}
	var peerB transport.PeerID
	for _, ev := range events.waitFor(t, session.PeerAdmitted, "*", 2) {
		if ev.Peer != peerA {
			peerB = ev.Peer
		}
	}

	// A third identity holding the valid secret never reaches the session.
	cl, err := transport.NewClient(transport.ClientOptions{
		Token:    h.lis.Token(),
		Identity: transport.NewClientIdentity(),
		Logf:     testLogf(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 8*time.Second)
	conn, err := cl.Dial(dctx, testPort)
	dcancel()
	cl.Close()
	if err == nil {
		conn.Close()
		t.Fatal("a third peer connected after the allowlist was locked")
	}
	var ne net.Error
	if !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &ne) && ne.Timeout()) {
		t.Errorf("third peer got %v; want a timeout, so it cannot tell a locked server from no server", err)
	}

	// The first recipient comes back, and is served again.
	sc, closeA = h.dialAs(t, idA)
	downloadAll(t, sc, srcs, t.TempDir())
	closeA()

	for _, peer := range []transport.PeerID{peerA, peerB} {
		events.waitFor(t, session.PeerDone, peer, 1)
		progress := events.of(session.PeerProgress, peer)
		if len(progress) == 0 {
			t.Fatalf("no progress events for %s", peer)
		}
		if last := progress[len(progress)-1]; last.Done != m.TotalSize || last.Total != m.TotalSize {
			t.Errorf("%s: last progress %d/%d, want %d/%d", peer, last.Done, last.Total, m.TotalSize, m.TotalSize)
		}
	}
	events.waitFor(t, session.PeerAdmitted, "*", 2)
	events.waitFor(t, session.PeerGone, peerA, 2)
	events.waitFor(t, session.PeerGone, peerB, 1)
}

// TestRecipientsUnlimited: with no limit, any number of recipients holding
// the invitation can download, and nothing is locked.
func TestRecipientsUnlimited(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	p := randFile(t, t.TempDir(), "f.bin", wire.ChunkSize+1)
	m, srcs, err := dropfs.BuildManifest([]string{p}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	events := &eventLog{}
	h := startServer(t, region, session.ServerConfig{Manifest: m, Sources: srcs, OnEvent: events.add})

	for range 3 {
		sc, closeAll := h.dial(t, false)
		downloadAll(t, sc, srcs, t.TempDir())
		closeAll()
	}
	if h.srv.TransportLocked() {
		t.Error("an unlimited invitation locked the transport")
	}
	admitted := events.waitFor(t, session.PeerAdmitted, "*", 3)
	for _, ev := range admitted {
		events.waitFor(t, session.PeerDone, ev.Peer, 1)
	}
}

// TestReceiveNestedUploads uploads several files with nested names on one
// connection and checks where they land and what the server reports.
func TestReceiveNestedUploads(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)
	outDir := t.TempDir()
	events := &eventLog{}
	h := startServer(t, region, session.ServerConfig{
		Manifest: dropfs.ReceiveManifest(),
		OutDir:   outDir,
		OnEvent:  events.add,
	})

	srcDir := t.TempDir()
	uploads := []struct {
		name string
		size int
	}{
		{"docs/2024/report.pdf", wire.ChunkSize + 300},
		{"docs/summary.txt", 40},
		{"top.bin", 5},
		{"docs/2024/empty.txt", 0},
	}
	sc, closeAll := h.dial(t, false)
	if _, err := sc.Manifest(); err != nil {
		t.Fatal(err)
	}
	var srcs []string
	for i, u := range uploads {
		p := randFile(t, srcDir, fmt.Sprintf("src%d", i), u.size)
		srcs = append(srcs, p)
		if err := sc.Upload(context.Background(), p, u.name); err != nil {
			t.Fatalf("Upload(%s): %v", u.name, err)
		}
	}
	if err := sc.Done(); err != nil {
		t.Fatal(err)
	}
	closeAll()

	for i, u := range uploads {
		sameBytes(t, srcs[i], filepath.Join(outDir, filepath.FromSlash(u.name)))
	}
	received := events.waitFor(t, session.Received, "*", len(uploads))
	for i, ev := range received {
		if ev.File != uploads[i].name || ev.Total != uint64(uploads[i].size) ||
			ev.Path != filepath.Join(outDir, filepath.FromSlash(uploads[i].name)) {
			t.Errorf("Received event %d = %+v, want %s (%d bytes)", i, ev, uploads[i].name, uploads[i].size)
		}
	}
	peer := received[0].Peer
	events.waitFor(t, session.PeerDone, peer, 1)
	events.waitFor(t, session.PeerGone, peer, 1)
}
