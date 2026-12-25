//go:build !js

package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/invite"

	"tailscale.com/tstest/integration"
	"tailscale.com/types/logger"
)

// These tests run whole transfers through the engine over a real tunnel and
// a relay started here. They never enable relay-only mode: that is
// process-wide, and is covered where each test gets its own process, in
// internal/e2e.

// relayRegion starts a local DERP+STUN server and returns its region as JSON.
func relayRegion(t *testing.T) string {
	t.Helper()
	dm := integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1")
	b, err := json.Marshal(dm.Regions[1])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// isolate keeps the engine's caches and identity out of the real home
// directory.
func isolate(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
}

// recorder collects events and lets a test wait for one.
type recorder struct {
	t  *testing.T
	mu sync.Mutex
	ev []Event
	ch chan struct{}
}

func newRecorder(t *testing.T) *recorder { return &recorder{t: t, ch: make(chan struct{}, 1)} }

func (r *recorder) emit(ev Event) {
	r.mu.Lock()
	r.ev = append(r.ev, ev)
	r.mu.Unlock()
	select {
	case r.ch <- struct{}{}:
	default:
	}
}

func (r *recorder) all() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.ev...)
}

func (r *recorder) find(match func(Event) bool) (Event, bool) {
	for _, ev := range r.all() {
		if match(ev) {
			return ev, true
		}
	}
	return Event{}, false
}

// wait blocks until an event matches, and fails the test if none does.
func (r *recorder) wait(what string, match func(Event) bool) Event {
	r.t.Helper()
	deadline := time.After(60 * time.Second)
	for {
		if ev, ok := r.find(match); ok {
			return ev
		}
		select {
		case <-r.ch:
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			r.t.Fatalf("no %s event arrived; saw %v", what, r.kinds())
		}
	}
}

func (r *recorder) kinds() []string {
	var out []string
	for _, ev := range r.all() {
		s := ev.Event
		if ev.State != "" {
			s += ":" + ev.State
		}
		if ev.Event == EvLog {
			s += "(" + ev.Message + ")"
		}
		out = append(out, s)
	}
	return out
}

func (r *recorder) count(match func(Event) bool) int {
	n := 0
	for _, ev := range r.all() {
		if match(ev) {
			n++
		}
	}
	return n
}

func isKind(kind string) func(Event) bool { return func(ev Event) bool { return ev.Event == kind } }

func writeRand(t *testing.T, path string, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

func sameFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from what was sent (%d bytes, want %d)", path, len(got), len(want))
	}
}

// startShare runs Share in the background and returns once it has an
// invitation to hand out.
func startShare(t *testing.T, o ShareOptions) (invitation string, rec *recorder, done <-chan error) {
	t.Helper()
	rec = newRecorder(t)
	o.Emit = rec.emit
	if o.Expire == 0 {
		o.Expire = 2 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch := make(chan error, 1)
	go func() { ch <- Share(ctx, o) }()

	for {
		if ev, ok := rec.find(isKind(EvInvitation)); ok {
			return ev.Invitation, rec, ch
		}
		select {
		case err := <-ch:
			t.Fatalf("Share ended before it had an invitation: %v; saw %v", err, rec.kinds())
		case <-rec.ch:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func acceptInto(dir string) Decide {
	return func(context.Context, []FileInfo, uint64) (string, bool) { return dir, true }
}

func waitShare(t *testing.T, rec *recorder, done <-chan error, wantReason string) {
	t.Helper()
	select {
	case err := <-done:
		// An invitation for a set number of people that expires before
		// they have all been is the one ending that is also an error.
		if err != nil && !(wantReason == ReasonExpired && errors.Is(err, ErrUnclaimed)) {
			t.Fatalf("Share: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("Share did not finish; saw %v", rec.kinds())
	}
	end, ok := rec.find(isKind(EvEnd))
	if !ok || end.Reason != wantReason {
		t.Errorf("Share ended with %+v, want reason %q", end, wantReason)
	}
	if all := rec.all(); all[len(all)-1].Event != EvEnd {
		t.Errorf("the last event was %q, want the end", all[len(all)-1].Event)
	}
}

// TestSendAndReceiveATree is the common case end to end: a file and a folder
// offered to one person, who downloads them, after which the sender is done.
func TestSendAndReceiveATree(t *testing.T) {
	isolate(t)
	region := relayRegion(t)
	src, dst := t.TempDir(), t.TempDir()
	one := writeRand(t, filepath.Join(src, "report.pdf"), 300_000)
	two := writeRand(t, filepath.Join(src, "photos", "2024", "a.jpg"), 2_500_000)
	three := writeRand(t, filepath.Join(src, "photos", "b.jpg"), 10)

	inv, srec, done := startShare(t, ShareOptions{
		Paths:      []string{filepath.Join(src, "report.pdf"), filepath.Join(src, "photos")},
		Recipients: 1,
		Network:    Network{RelayRegion: region},
	})
	if !invite.IsDirect(inv) {
		t.Fatalf("with no broker the invitation should be a catdrop1_ string, got %q", inv)
	}
	offer, _ := srec.find(isKind(EvOffer))
	if len(offer.Files) != 3 || offer.TotalSize != 2_800_010 {
		t.Errorf("offer event: %+v", offer)
	}

	rrec := newRecorder(t)
	err := Receive(context.Background(), OpenOptions{
		Invitation:   inv,
		IdentityFile: filepath.Join(t.TempDir(), "client.key"),
		Emit:         rrec.emit,
	}, acceptInto(dst))
	if err != nil {
		t.Fatalf("Receive: %v; saw %v", err, rrec.kinds())
	}
	sameFile(t, filepath.Join(dst, "report.pdf"), one)
	sameFile(t, filepath.Join(dst, "photos", "2024", "a.jpg"), two)
	sameFile(t, filepath.Join(dst, "photos", "b.jpg"), three)

	if n := rrec.count(isKind(EvSaved)); n != 3 {
		t.Errorf("%d saved events, want 3", n)
	}
	if ev, ok := rrec.find(isKind(EvOpened)); !ok || !strings.Contains(ev.Hint, "3 files") {
		t.Errorf("opened event: %+v", ev)
	}
	var last Event
	for _, ev := range rrec.all() {
		if ev.Event == EvProgress {
			last = ev
		}
	}
	if last.OverallDone != 2_800_010 || last.OverallTotal != 2_800_010 {
		t.Errorf("the last progress event counted %d of %d overall", last.OverallDone, last.OverallTotal)
	}
	if end, _ := rrec.find(isKind(EvEnd)); end.Reason != ReasonComplete {
		t.Errorf("Receive ended with %+v", end)
	}

	// One recipient was admitted and has everything, so the sender is done
	// without being told to stop.
	waitShare(t, srec, done, ReasonComplete)
	if _, ok := srec.find(func(ev Event) bool { return ev.Event == EvPeer && ev.State == "done" }); !ok {
		t.Errorf("the sender never reported its recipient done; saw %v", srec.kinds())
	}
}

// TestSendToTwo: an invitation for two is finished only when both have it.
func TestSendToTwo(t *testing.T) {
	isolate(t)
	region := relayRegion(t)
	src := t.TempDir()
	want := writeRand(t, filepath.Join(src, "a.bin"), 1_200_000)

	inv, srec, done := startShare(t, ShareOptions{
		Paths:      []string{filepath.Join(src, "a.bin")},
		Recipients: 2,
		Network:    Network{RelayRegion: region},
	})

	for i := range 2 {
		dst := t.TempDir()
		err := Receive(context.Background(), OpenOptions{
			Invitation:   inv,
			IdentityFile: filepath.Join(t.TempDir(), "client.key"),
		}, acceptInto(dst))
		if err != nil {
			t.Fatalf("recipient %d: %v", i+1, err)
		}
		sameFile(t, filepath.Join(dst, "a.bin"), want)
		if i == 0 {
			select {
			case err := <-done:
				t.Fatalf("the sender stopped after one of two recipients: %v", err)
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	waitShare(t, srec, done, ReasonComplete)
}

// TestDeclineLeavesNothing: saying no to the offer downloads nothing, and is
// reported as the user's choice, not a failure.
func TestDeclineLeavesNothing(t *testing.T) {
	isolate(t)
	region := relayRegion(t)
	src, dst := t.TempDir(), t.TempDir()
	writeRand(t, filepath.Join(src, "a.bin"), 1000)

	inv, _, _ := startShare(t, ShareOptions{
		Paths: []string{filepath.Join(src, "a.bin")}, Recipients: 1,
		Network: Network{RelayRegion: region},
	})
	rrec := newRecorder(t)
	err := Receive(context.Background(), OpenOptions{
		Invitation: inv, IdentityFile: filepath.Join(t.TempDir(), "client.key"), Emit: rrec.emit,
	}, func(context.Context, []FileInfo, uint64) (string, bool) { return "", false })
	if !IsDeclined(err) {
		t.Fatalf("Receive: %v, want a declined error", err)
	}
	if end, _ := rrec.find(isKind(EvEnd)); end.Reason != ReasonInterrupted {
		t.Errorf("ended with %+v", end)
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 0 {
		t.Errorf("declining left %d entries behind", len(entries))
	}
}

// TestInboxAndPut: a drop box takes a file and a folder from one visitor, and
// is done when they leave.
func TestInboxAndPut(t *testing.T) {
	isolate(t)
	region := relayRegion(t)
	src := t.TempDir()
	inbox := filepath.Join(t.TempDir(), "incoming") // created on demand
	one := writeRand(t, filepath.Join(src, "notes.txt"), 5000)
	two := writeRand(t, filepath.Join(src, "set", "deep", "x.bin"), 1_500_000)

	inv, srec, done := startShare(t, ShareOptions{
		ReceiveDir: inbox,
		Recipients: 1,
		Network:    Network{RelayRegion: region},
	})

	rrec := newRecorder(t)
	err := Put(context.Background(), OpenOptions{
		Invitation: inv, IdentityFile: filepath.Join(t.TempDir(), "client.key"), Emit: rrec.emit,
	}, []string{filepath.Join(src, "notes.txt"), filepath.Join(src, "set")})
	if err != nil {
		t.Fatalf("Put: %v; saw %v", err, rrec.kinds())
	}
	sameFile(t, filepath.Join(inbox, "notes.txt"), one)
	sameFile(t, filepath.Join(inbox, "set", "deep", "x.bin"), two)
	if n := rrec.count(isKind(EvUploaded)); n != 2 {
		t.Errorf("%d uploaded events, want 2", n)
	}

	waitShare(t, srec, done, ReasonComplete)
	if n := srec.count(isKind(EvReceived)); n != 2 {
		t.Errorf("the inbox reported %d files received, want 2", n)
	}
}

// TestWrongVerb: opening an offer with Put, or a drop box with Receive, says
// which command to use instead.
func TestWrongVerb(t *testing.T) {
	isolate(t)
	region := relayRegion(t)
	src := t.TempDir()
	writeRand(t, filepath.Join(src, "a.bin"), 1000)

	inv, _, _ := startShare(t, ShareOptions{
		Paths: []string{filepath.Join(src, "a.bin")}, Recipients: 0,
		Network: Network{RelayRegion: region},
	})
	err := Put(context.Background(), OpenOptions{Invitation: inv, Ephemeral: true},
		[]string{filepath.Join(src, "a.bin")})
	if err == nil || !strings.Contains(err.Error(), "catdrop get") {
		t.Errorf("Put into an offer: %v", err)
	}
}

// fakeBroker is the invitation broker, as far as these tests need it.
type fakeBroker struct {
	mu     sync.Mutex
	stored map[string][]byte
	uses   map[string]int
	puts   int
}

func (b *fakeBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/i":
		var req invite.PutRequest
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &req)
		c, _ := base64.RawURLEncoding.DecodeString(req.Ciphertext)
		b.puts++
		id := "inv" + string(rune('a'+b.puts))
		b.stored[id], b.uses[id] = c, req.MaxUses
		json.NewEncoder(w).Encode(invite.PutResponse{ID: id, DeleteToken: "del"})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/i/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/i/")
		if b.uses[id] <= 0 {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		b.uses[id]--
		json.NewEncoder(w).Encode(invite.GetResponse{
			Ciphertext:    base64.RawURLEncoding.EncodeToString(b.stored[id]),
			UsesRemaining: b.uses[id],
		})
	case r.Method == http.MethodDelete:
		delete(b.stored, strings.TrimPrefix(r.URL.Path, "/api/i/"))
		w.Write([]byte(`{"deleted":true}`))
	default:
		http.NotFound(w, r)
	}
}

// TestShortLink: with a broker the invitation is a link, it opens once per
// recipient, and the stored copy is withdrawn when the sender finishes.
func TestShortLink(t *testing.T) {
	isolate(t)
	region := relayRegion(t)
	broker := &fakeBroker{stored: map[string][]byte{}, uses: map[string]int{}}
	bsrv := httptest.NewServer(broker)
	defer bsrv.Close()
	src, dst := t.TempDir(), t.TempDir()
	want := writeRand(t, filepath.Join(src, "a.bin"), 50_000)

	inv, srec, done := startShare(t, ShareOptions{
		Paths: []string{filepath.Join(src, "a.bin")}, Recipients: 1,
		Network: Network{RelayRegion: region, Broker: bsrv.URL},
	})
	if !strings.HasPrefix(inv, bsrv.URL+"/i/") || !strings.Contains(inv, "#") {
		t.Fatalf("with a broker the invitation should be a link, got %q", inv)
	}
	if ev, _ := srec.find(isKind(EvInvitation)); ev.Kind != "link" || ev.Recipients != 1 || ev.ExpiresAt == 0 {
		t.Errorf("invitation event: %+v", ev)
	}

	err := Receive(context.Background(), OpenOptions{
		Invitation: inv, IdentityFile: filepath.Join(t.TempDir(), "client.key"),
	}, acceptInto(dst))
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	sameFile(t, filepath.Join(dst, "a.bin"), want)
	waitShare(t, srec, done, ReasonComplete)

	broker.mu.Lock()
	left := len(broker.stored)
	broker.mu.Unlock()
	if left != 0 {
		t.Errorf("the broker still holds %d invitation(s) after the sender finished", left)
	}
}

// TestExpire: an invitation nobody opens ends on its own.
func TestExpire(t *testing.T) {
	isolate(t)
	region := relayRegion(t)
	src := t.TempDir()
	writeRand(t, filepath.Join(src, "a.bin"), 1000)

	_, srec, done := startShare(t, ShareOptions{
		Paths: []string{filepath.Join(src, "a.bin")}, Recipients: 1,
		Expire:  2 * time.Second,
		Network: Network{RelayRegion: region},
	})
	waitShare(t, srec, done, ReasonExpired)
	if end, _ := srec.find(isKind(EvEnd)); !strings.Contains(end.Message, "0 of 1") {
		t.Errorf("the end does not say nobody came: %+v", end)
	}
}

func TestShareRejectsBadOptions(t *testing.T) {
	for name, o := range map[string]ShareOptions{
		"no files":       {Expire: time.Minute},
		"no expiry":      {Paths: []string{"x"}},
		"negative count": {Paths: []string{"x"}, Expire: time.Minute, Recipients: -1},
		"missing file":   {Paths: []string{filepath.Join(t.TempDir(), "nope")}, Expire: time.Minute},
		"no relay":       {Paths: []string{os.Args[0]}, Expire: time.Minute},
		"bad allow key":  {Paths: []string{os.Args[0]}, Expire: time.Minute, Allow: []string{"nodekey:zz"}},
	} {
		rec := newRecorder(t)
		o.Emit = rec.emit
		if err := Share(context.Background(), o); err == nil {
			t.Errorf("%s: Share succeeded", name)
		}
		if end, ok := rec.find(isKind(EvEnd)); !ok || end.Reason != ReasonError || end.Message == "" {
			t.Errorf("%s: the end event was %+v", name, end)
		}
	}
}

func TestListUploads(t *testing.T) {
	dir := t.TempDir()
	writeRand(t, filepath.Join(dir, "a.txt"), 3)
	writeRand(t, filepath.Join(dir, "d", "b.txt"), 4)
	writeRand(t, filepath.Join(dir, "d", "e", "c.txt"), 5)
	if err := os.Symlink(filepath.Join(dir, "a.txt"), filepath.Join(dir, "d", "link")); err != nil {
		t.Skip("no symlinks here")
	}
	em := newEmitter(nil)

	got, total, err := listUploads([]string{filepath.Join(dir, "a.txt"), filepath.Join(dir, "d")}, em)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, u := range got {
		names = append(names, u.name)
	}
	if want := "a.txt d/b.txt d/e/c.txt"; strings.Join(names, " ") != want || total != 12 {
		t.Errorf("got %q totalling %d, want %q totalling 12 (the symlink left out)", names, total, want)
	}

	if _, _, err := listUploads([]string{filepath.Join(dir, "a.txt"), filepath.Join(dir, "a.txt")}, em); err == nil {
		t.Error("the same name twice was accepted")
	}
	empty := filepath.Join(dir, "empty")
	os.Mkdir(empty, 0o700)
	if _, _, err := listUploads([]string{empty}, em); err == nil {
		t.Error("an empty folder was accepted")
	}
}

// TestDeadRelay: an invitation made with a relay nobody can reach would look
// like any other and never open. The sender has to be told instead, soon, and
// must not be given one to hand out.
func TestDeadRelay(t *testing.T) {
	isolate(t)
	file := filepath.Join(t.TempDir(), "a.txt")
	writeRand(t, file, 10)

	// A port that was free a moment ago, and a server that is no relay.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	web := httptest.NewTLSServer(http.NotFoundHandler())
	defer web.Close()
	pin := sha256.Sum256(web.Certificate().Raw)

	for name, tc := range map[string]struct{ region, want string }{
		"nothing there": {
			fmt.Sprintf(`{"RegionID":1,"Nodes":[{"Name":"n","RegionID":1,"HostName":"127.0.0.1","DERPPort":%d}]}`, closed),
			"nothing is listening",
		},
		"not a relay": {
			fmt.Sprintf(`{"RegionID":1,"Nodes":[{"Name":"n","RegionID":1,"HostName":"127.0.0.1","DERPPort":%d,"CertName":"sha256-raw:%x"}]}`,
				web.Listener.Addr().(*net.TCPAddr).Port, pin),
			"not a relay",
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := newRecorder(t)
			start := time.Now()
			err := Share(context.Background(), ShareOptions{
				Network: Network{RelayRegion: tc.region},
				Paths:   []string{file}, Recipients: 1, Expire: time.Minute, Emit: rec.emit,
			})
			if CodeOf(err) != CodeRelay || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "127.0.0.1") {
				t.Errorf("Share returned %v (code %q), want an unreachable relay at 127.0.0.1: %q", err, CodeOf(err), tc.want)
			}
			if d := time.Since(start); d > 20*time.Second {
				t.Errorf("it took %v to say so", d)
			}
			if ev, ok := rec.find(isKind(EvInvitation)); ok {
				t.Errorf("an invitation nobody can open was handed out: %+v", ev)
			}
		})
	}
}
