package session

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// fakeConn is one end of an in-memory pipe, presented as a transport
// connection from a chosen peer.
type fakeConn struct {
	net.Conn
	peer transport.PeerID
	// key is the identity VerifyPeerKey confirms for this connection.
	key transport.PeerKey
}

func (c *fakeConn) PeerID() transport.PeerID { return c.peer }

func (c *fakeConn) VerifyPeerKey(pk transport.PeerKey) bool { return c.key != "" && pk == c.key }

// fakeListener hands over connections the test makes, and records what the
// server asked the transport to lock to.
type fakeListener struct {
	conns chan transport.Conn

	mu       sync.Mutex
	allowed  [][]transport.PeerKey
	allowErr error
}

func (l *fakeListener) Token() transport.Token { return "fake" }

func (l *fakeListener) Accept(ctx context.Context) (transport.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *fakeListener) AllowOnly(pks ...transport.PeerKey) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.allowErr != nil {
		return l.allowErr
	}
	if len(l.allowed) > 0 {
		return errors.New("already locked")
	}
	l.allowed = append(l.allowed, append([]transport.PeerKey(nil), pks...))
	return nil
}

func (l *fakeListener) locks() [][]transport.PeerKey {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]transport.PeerKey(nil), l.allowed...)
}

func (l *fakeListener) Drain(context.Context) error { return nil }
func (l *fakeListener) Close() error                { return nil }

// recorder collects server events.
type recorder struct {
	mu  sync.Mutex
	evs []ServerEvent
}

func (r *recorder) add(ev ServerEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, ev)
}

func (r *recorder) all() []ServerEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ServerEvent(nil), r.evs...)
}

// of returns the events of one kind for one peer.
func (r *recorder) of(kind EventKind, peer transport.PeerID) []ServerEvent {
	var out []ServerEvent
	for _, ev := range r.all() {
		if ev.Kind == kind && ev.Peer == peer {
			out = append(out, ev)
		}
	}
	return out
}

// waitFor polls until n events of kind have arrived for peer. Events from a
// connection's end are emitted after the client has already returned, so
// tests have to wait for them.
func (r *recorder) waitFor(t *testing.T, kind EventKind, peer transport.PeerID, n int) []ServerEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := r.of(kind, peer)
		if len(got) >= n || time.Now().After(deadline) {
			if len(got) != n {
				t.Fatalf("%v events for %q: got %d, want %d (all events: %v)", kind, peer, len(got), n, r.all())
			}
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// logRecorder collects log lines.
type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRecorder) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logRecorder) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

type testServer struct {
	lis    *fakeListener
	srv    *Server
	secret [wire.SecretSize]byte
	events *recorder
	log    *logRecorder
}

func newTestServer(t *testing.T, cfg ServerConfig) *testServer {
	t.Helper()
	ts := &testServer{
		lis:    &fakeListener{conns: make(chan transport.Conn)},
		events: &recorder{},
		log:    &logRecorder{},
	}
	rand.Read(ts.secret[:])
	cfg.Listener = ts.lis
	cfg.Secret = ts.secret
	cfg.Logf = ts.log.logf
	cfg.OnEvent = ts.events.add
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts.srv = srv
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx)
	return ts
}

// peer is a client identity for the fake transport.
type peer struct {
	id  transport.PeerID
	key transport.PeerKey
}

func newPeer(t *testing.T, id string) peer {
	t.Helper()
	raw := make([]byte, 32)
	rand.Read(raw)
	k, err := transport.PeerKeyFromRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	return peer{id: transport.PeerID(id), key: k}
}

// dial connects as p, claiming claim in HELLO, and returns the client or the
// HELLO error.
func (ts *testServer) dial(t *testing.T, p peer, claim transport.PeerKey) (*Client, error) {
	t.Helper()
	cli, srv := net.Pipe()
	ts.lis.conns <- &fakeConn{Conn: srv, peer: p.id, key: p.key}
	c, err := NewClient(ClientConfig{Conn: cli, Secret: ts.secret, PeerKey: claim})
	if err != nil {
		cli.Close()
		return nil, err
	}
	t.Cleanup(func() { c.Close() })
	return c, nil
}

// mustDial is dial with an honest claim, failing the test on refusal.
func (ts *testServer) mustDial(t *testing.T, p peer) *Client {
	t.Helper()
	c, err := ts.dial(t, p, p.key)
	if err != nil {
		t.Fatalf("peer %s: %v", p.id, err)
	}
	return c
}

// sendManifest builds a three-file offer: big.bin of three chunks plus a
// bit, empty.bin, and small.bin, in that order.
func sendManifest(t *testing.T) (*wire.Manifest, []dropfs.Source) {
	t.Helper()
	dir := t.TempDir()
	big := make([]byte, wire.ChunkSize*3+10)
	rand.Read(big)
	os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o600)
	os.WriteFile(filepath.Join(dir, "empty.bin"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "small.bin"), []byte("small"), 0o600)
	m, srcs, err := dropfs.BuildManifest([]string{
		filepath.Join(dir, "big.bin"), filepath.Join(dir, "empty.bin"), filepath.Join(dir, "small.bin"),
	}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return m, srcs
}

func TestRecipientsBindsFirstN(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs, Recipients: 2})
	a, b, c := newPeer(t, "a"), newPeer(t, "b"), newPeer(t, "c")

	ts.mustDial(t, a).Close()
	if locks := ts.lis.locks(); len(locks) != 0 || ts.srv.TransportLocked() {
		t.Fatalf("locked after the first of two recipients: %v", locks)
	}
	ts.mustDial(t, b).Close()
	locks := ts.lis.locks()
	if len(locks) != 1 || len(locks[0]) != 2 || locks[0][0] != a.key || locks[0][1] != b.key {
		t.Fatalf("transport locks = %v, want one lock to [a b]", locks)
	}
	if !ts.srv.TransportLocked() {
		t.Error("TransportLocked is false after the lock engaged")
	}

	start := time.Now()
	if _, err := ts.dial(t, c, c.key); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("a third peer got %v; want the same refusal as a bad secret", err)
	}
	if d := time.Since(start); d < helloFailDelay {
		t.Errorf("the refusal took %v; a bad secret takes at least %v, so the two could be told apart", d, helloFailDelay)
	}

	// Both recipients can come back, for a resume.
	ts.mustDial(t, a).Close()
	ts.mustDial(t, b).Close()
	ts.events.waitFor(t, PeerAdmitted, "a", 1)
	ts.events.waitFor(t, PeerAdmitted, "b", 1)
	ts.events.waitFor(t, PeerGone, "a", 2)
}

// TestRecipientsUnverifiedKeepsApplicationPin: one recipient's identity does
// not check out, so the transport lock cannot cover everyone and must not
// engage at all; the binding is then enforced here alone.
func TestRecipientsUnverifiedKeepsApplicationPin(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs, Recipients: 2})
	a, b, c := newPeer(t, "a"), newPeer(t, "b"), newPeer(t, "c")

	ts.mustDial(t, a).Close()
	// b claims a's key, which does not match b's address.
	if _, err := ts.dial(t, b, a.key); err != nil {
		t.Fatal(err)
	}
	if locks := ts.lis.locks(); len(locks) != 0 || ts.srv.TransportLocked() {
		t.Fatalf("the transport lock engaged with an unverified recipient: %v", locks)
	}
	if !ts.log.has("WARNING") || !ts.log.has("application only") {
		t.Errorf("no warning about the weaker binding; log: %q", ts.log.lines)
	}
	if _, err := ts.dial(t, c, c.key); err == nil {
		t.Error("a third peer was admitted past the application-level pin")
	}
	if _, err := ts.dial(t, b, ""); err != nil {
		t.Errorf("a recipient admitted earlier was refused on reconnect: %v", err)
	}
}

func TestRecipientsNoIdentityClaim(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})
	a, b := newPeer(t, "a"), newPeer(t, "b")
	if _, err := ts.dial(t, a, ""); err != nil {
		t.Fatal(err)
	}
	if ts.srv.TransportLocked() {
		t.Error("the transport lock engaged without an identity")
	}
	if !ts.log.has("no usable identity") {
		t.Errorf("no warning about the missing identity; log: %q", ts.log.lines)
	}
	if _, err := ts.dial(t, b, b.key); err == nil {
		t.Error("a second peer was admitted to a one-recipient invitation")
	}
}

func TestRecipientsUnlimited(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs})
	for _, id := range []string{"a", "b", "c", "d"} {
		ts.mustDial(t, newPeer(t, id)).Close()
	}
	if locks := ts.lis.locks(); len(locks) != 0 {
		t.Errorf("an unlimited invitation locked the transport: %v", locks)
	}
}

// TestRecipientsWithoutPeerID: a transport that cannot identify a connection
// leaves nothing to bind to, so the binding is abandoned once, loudly --
// unless it is already complete, in which case the stranger is refused.
func TestRecipientsWithoutPeerID(t *testing.T) {
	m, srcs := sendManifest(t)

	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})
	ts.mustDial(t, peer{}).Close()
	if !ts.log.has("NOT bound") {
		t.Errorf("no warning that the invitation is unbound; log: %q", ts.log.lines)
	}
	ts.mustDial(t, newPeer(t, "b")).Close()
	ts.mustDial(t, peer{}).Close()

	full := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})
	full.mustDial(t, newPeer(t, "a")).Close()
	if _, err := full.dial(t, peer{}, ""); err == nil {
		t.Error("an unidentifiable connection was admitted to a full invitation")
	}
}

func TestRecipientsLockFailureFallsBack(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs, Recipients: 1})
	ts.lis.allowErr = errors.New("boom")
	ts.mustDial(t, newPeer(t, "a")).Close()
	if ts.srv.TransportLocked() {
		t.Error("TransportLocked is true though AllowOnly failed")
	}
	if !ts.log.has("could not lock") {
		t.Errorf("no warning about the failed lock; log: %q", ts.log.lines)
	}
	if _, err := ts.dial(t, newPeer(t, "b"), ""); err == nil {
		t.Error("a second peer was admitted after the lock failed")
	}
}

// TestSendEventsPerPeer: each recipient's progress is its own, accumulates
// across a reconnect, and completes exactly once.
func TestSendEventsPerPeer(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs})
	a, b := newPeer(t, "a"), newPeer(t, "b")

	// a fetches the first file, drops, and comes back for the second.
	ca := ts.mustDial(t, a)
	dirA := t.TempDir()
	if _, err := ca.Download(context.Background(), m, 0, dirA); err != nil {
		t.Fatal(err)
	}
	ca.Close()
	ts.events.waitFor(t, PeerGone, "a", 1)
	if got := ts.events.of(PeerDone, "a"); len(got) != 0 {
		t.Fatalf("a was done with small.bin still unsent: %v", got)
	}

	// b fetches everything while a is away; that must not count for a.
	cb := ts.mustDial(t, b)
	for i := range m.Files {
		if _, err := cb.Download(context.Background(), m, i, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	// Having been sent everything is not having it: only b's word is.
	if got := ts.events.of(PeerDone, "b"); len(got) != 0 {
		t.Fatalf("b was done before saying so: %v", got)
	}
	if err := cb.Done(); err != nil {
		t.Fatal(err)
	}
	ts.events.waitFor(t, PeerDone, "b", 1)
	if got := ts.events.of(PeerDone, "a"); len(got) != 0 {
		t.Fatalf("b's download completed a: %v", got)
	}

	// a resumes with the files it is missing.
	ca = ts.mustDial(t, a)
	for i := 1; i < len(m.Files); i++ {
		if _, err := ca.Download(context.Background(), m, i, dirA); err != nil {
			t.Fatal(err)
		}
	}
	// Saying it twice counts once.
	ca.Done()
	ca.Done()
	ca.Close()
	cb.Close()

	for _, p := range []transport.PeerID{"a", "b"} {
		ts.events.waitFor(t, PeerAdmitted, p, 1)
		progress := ts.events.of(PeerProgress, p)
		last := progress[len(progress)-1]
		if last.Done != m.TotalSize || last.Total != m.TotalSize {
			t.Errorf("%s: last progress %d/%d, want %d/%d", p, last.Done, last.Total, m.TotalSize, m.TotalSize)
		}
		for i := 1; i < len(progress); i++ {
			if progress[i].Done < progress[i-1].Done {
				t.Errorf("%s: progress went backwards: %v", p, progress)
			}
		}
	}
	// a finished on its second connection, counting what its first got.
	ts.events.waitFor(t, PeerDone, "a", 1)
	ts.events.waitFor(t, PeerDone, "b", 1)
	ts.events.waitFor(t, PeerGone, "a", 2)
	ts.events.waitFor(t, PeerGone, "b", 1)
}

// TestSendEventsEmptyOffer: an offer with nothing to serve is complete as
// soon as the peer has the manifest.
func TestSendEventsEmptyOffer(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "empty"), nil, 0o600)
	m, srcs, err := dropfs.BuildManifest([]string{filepath.Join(dir, "empty")}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs})
	c := ts.mustDial(t, newPeer(t, "a"))
	if _, err := c.Manifest(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Manifest(); err != nil {
		t.Fatal(err)
	}
	if err := c.Done(); err != nil {
		t.Fatal(err)
	}
	c.Close()
	ts.events.waitFor(t, PeerGone, "a", 1)
	ts.events.waitFor(t, PeerDone, "a", 1)
}

// TestDoneIsTheClientsWord: a recipient who already had part of the offer,
// from an earlier run of the sender, is sent only the rest. It is done when
// it says so, not when some count of what was sent here is reached.
func TestDoneIsTheClientsWord(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs})
	c := ts.mustDial(t, newPeer(t, "a"))
	if _, err := c.Download(context.Background(), m, len(m.Files)-1, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := c.Done(); err != nil {
		t.Fatal(err)
	}
	ts.events.waitFor(t, PeerDone, "a", 1)
	c.Close()
}

// TestCutOffUploadIsNotDone: a visitor to a drop box whose upload ends
// between two frames of a file has not finished, and nor has one who left
// without saying they had.
func TestCutOffUploadIsNotDone(t *testing.T) {
	ts := newTestServer(t, ServerConfig{Manifest: dropfs.ReceiveManifest(), OutDir: t.TempDir()})
	c := ts.mustDial(t, newPeer(t, "a"))
	p := filepath.Join(t.TempDir(), "a.txt")
	os.WriteFile(p, []byte("whole"), 0o600)
	if err := c.Upload(context.Background(), p, "a.txt"); err != nil {
		t.Fatal(err)
	}
	// The second file is announced, part of it sent, and the stream ends.
	if err := c.w.WriteFrame(wire.TypePutBegin, wire.EncodePutBegin(wire.PutBegin{Name: "big.iso", Size: 10})); err != nil {
		t.Fatal(err)
	}
	if err := c.w.WriteFrame(wire.TypePutData, []byte("12345")); err != nil {
		t.Fatal(err)
	}
	c.cfg.Conn.Close()
	ts.events.waitFor(t, PeerGone, "a", 1)
	if got := ts.events.of(PeerDone, "a"); len(got) != 0 {
		t.Errorf("an upload cut off part-way counted as the visitor being done: %v", got)
	}

	// The same visitor comes back, sends the rest, and says so.
	c = ts.mustDial(t, newPeer(t, "a"))
	if err := c.Upload(context.Background(), p, "b.txt"); err != nil {
		t.Fatal(err)
	}
	if got := ts.events.of(PeerDone, "a"); len(got) != 0 {
		t.Errorf("done before saying so: %v", got)
	}
	if err := c.Done(); err != nil {
		t.Fatal(err)
	}
	ts.events.waitFor(t, PeerDone, "a", 1)
	c.Close()
}

// TestPartialChunkDoesNotCount: progress counts whole chunks a peer was
// actually sent, so asking for one byte of each cannot fake completion.
func TestPartialChunkDoesNotCount(t *testing.T) {
	m, srcs := sendManifest(t)
	ts := newTestServer(t, ServerConfig{Manifest: m, Sources: srcs})
	c := ts.mustDial(t, newPeer(t, "a"))
	for i := range m.Files[0].NumChunks() {
		off, _ := m.Files[0].ChunkRange(i)
		if err := c.w.WriteFrame(wire.TypeGet, wire.EncodeGet(wire.Get{FileIndex: 0, Offset: off, Length: 1})); err != nil {
			t.Fatal(err)
		}
		for {
			typ, _, err := c.r.ReadFrame()
			if err != nil {
				t.Fatal(err)
			}
			if typ == wire.TypeEnd {
				break
			}
		}
	}
	c.Close()
	ts.events.waitFor(t, PeerGone, "a", 1)
	if got := ts.events.of(PeerDone, "a"); len(got) != 0 {
		t.Errorf("one byte of each chunk completed the peer: %v", got)
	}
	for _, ev := range ts.events.of(PeerProgress, "a") {
		if ev.Done != 0 {
			t.Errorf("partial chunks counted as %d bytes served", ev.Done)
		}
	}
}

// TestReceiveNestedUploads: several uploads with nested names on one
// connection land in matching sub-directories, never overwrite, and report
// each arrival and the clean end.
func TestReceiveNestedUploads(t *testing.T) {
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "top.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := newTestServer(t, ServerConfig{Manifest: dropfs.ReceiveManifest(), OutDir: out})
	c := ts.mustDial(t, newPeer(t, "a"))

	src := t.TempDir()
	uploads := map[string][]byte{
		"photos/2024/a.jpg": bytes.Repeat([]byte("a"), wire.ChunkSize+5),
		"photos/b.jpg":      []byte("b"),
		"top.txt":           []byte("new"),
		"empty/zero.bin":    nil,
	}
	for name, body := range uploads {
		p := filepath.Join(src, strings.ReplaceAll(name, "/", "_"))
		os.WriteFile(p, body, 0o600)
		if err := c.Upload(context.Background(), p, name); err != nil {
			t.Fatalf("Upload(%s): %v", name, err)
		}
	}
	if err := c.Done(); err != nil {
		t.Fatal(err)
	}
	c.Close()

	landed := map[string]string{
		"photos/2024/a.jpg": "photos/2024/a.jpg",
		"photos/b.jpg":      "photos/b.jpg",
		"top.txt":           "top (2).txt",
		"empty/zero.bin":    "empty/zero.bin",
	}
	for name, rel := range landed {
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(rel)))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !bytes.Equal(got, uploads[name]) {
			t.Errorf("%s landed with different contents", name)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(out, "top.txt")); string(got) != "keep" {
		t.Error("an upload overwrote a file the recipient already had")
	}
	// No temporary files are left behind.
	filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if strings.HasSuffix(p, dropfs.PartSuffix) {
			t.Errorf("leftover temporary file %s", p)
		}
		return nil
	})

	received := ts.events.waitFor(t, Received, "a", len(uploads))
	for _, ev := range received {
		rel, ok := landed[ev.File]
		if !ok {
			t.Errorf("Received names %q, which was not uploaded", ev.File)
			continue
		}
		if ev.Path != filepath.Join(out, filepath.FromSlash(rel)) {
			t.Errorf("Received %s at %s, want %s", ev.File, ev.Path, rel)
		}
		if ev.Total != uint64(len(uploads[ev.File])) {
			t.Errorf("Received %s with size %d, want %d", ev.File, ev.Total, len(uploads[ev.File]))
		}
	}
	for _, ev := range ts.events.of(PeerProgress, "a") {
		if _, ok := uploads[ev.File]; !ok || ev.Total != uint64(len(uploads[ev.File])) || ev.Done > ev.Total {
			t.Errorf("bad progress event %+v", ev)
		}
	}
	ts.events.waitFor(t, PeerDone, "a", 1)
	ts.events.waitFor(t, PeerGone, "a", 1)
	evs := ts.events.all()
	if evs[len(evs)-1].Kind != PeerGone {
		t.Errorf("PeerGone is not the last event: %v", evs)
	}
}

// TestReceiveRefusesTraversal sends PUT_BEGIN frames directly, since the
// client refuses to announce these names in the first place.
func TestReceiveRefusesTraversal(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	os.Mkdir(out, 0o700)
	ts := newTestServer(t, ServerConfig{Manifest: dropfs.ReceiveManifest(), OutDir: out})
	for _, name := range []string{"../escape.txt", "a/../../escape.txt", `..\escape.txt`} {
		c := ts.mustDial(t, newPeer(t, "a"))
		if err := c.w.WriteFrame(wire.TypePutBegin, wire.EncodePutBegin(wire.PutBegin{Name: name, Size: 1})); err != nil {
			t.Fatal(err)
		}
		typ, p, err := c.r.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if typ != wire.TypeErr || !strings.Contains(string(p), "unacceptable") {
			t.Errorf("PUT_BEGIN %q got %v %q; want an ERR", name, typ, p)
		}
		c.Close()
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(out), "escape.txt")); !os.IsNotExist(err) {
		t.Error("an upload escaped the output directory")
	}
	if got := ts.events.of(PeerDone, "a"); len(got) != 0 {
		t.Errorf("a connection that received nothing reported PeerDone: %v", got)
	}
}

func TestUploadRefusesTraversalLocally(t *testing.T) {
	ts := newTestServer(t, ServerConfig{Manifest: dropfs.ReceiveManifest(), OutDir: t.TempDir()})
	c := ts.mustDial(t, newPeer(t, "a"))
	p := filepath.Join(t.TempDir(), "f")
	os.WriteFile(p, []byte("x"), 0o600)
	if err := c.Upload(context.Background(), p, "../f"); err == nil {
		t.Error("Upload announced a name that climbs out of the destination")
	}
}
