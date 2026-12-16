package e2e

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// TestCancelUnblocksStalledDownload is Ctrl-C during a download whose sender
// has gone quiet, over a real tunnel. The sender answers the GET with one
// chunk and then neither sends nor closes, so the recipient is blocked in a
// read with nothing left to arrive. Cancelling must end the download
// promptly, keep the chunk that did arrive, and close without waiting out
// the linger meant for a clean finish.
//
// The session tests cover the same over an in-memory pipe; this one is what
// shows tailcat's own connection honours the deadline the fix relies on.
func TestCancelUnblocksStalledDownload(t *testing.T) {
	t.Parallel()
	region := relayRegion(t)

	id, err := transport.NewIdentityFromRegionJSON(region)
	if err != nil {
		t.Fatal(err)
	}
	lis, err := transport.Listen(transport.ListenOptions{Identity: id, Port: testPort, Logf: testLogf(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lis.Close() })
	var secret [wire.SecretSize]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}

	src := randFile(t, t.TempDir(), "big.bin", wire.ChunkSize*4)
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := dropfs.BuildManifest([]string{src}, dropfs.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// A sender that stalls after the first chunk, until the test is over.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	go func() {
		c, err := lis.Accept(context.Background())
		if err != nil {
			return
		}
		defer c.Close()
		r, w := wire.NewReader(c), wire.NewWriter(c)
		if _, _, err := r.ReadFrame(); err != nil { // HELLO
			return
		}
		w.WriteFrame(wire.TypeOK, nil)
		if _, _, err := r.ReadFrame(); err != nil { // MANIFEST
			return
		}
		b, _ := m.Encode()
		w.WriteFrame(wire.TypeManifestRes, b)
		if _, _, err := r.ReadFrame(); err != nil { // GET
			return
		}
		w.WriteFrame(wire.TypeData, data[:wire.ChunkSize])
		<-release
	}()

	sc, closeAll, err := dialToken(t, lis.Token(), secret, transport.NewClientIdentity())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	got, err := sc.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	firstChunk := make(chan struct{})
	sc.SetProgress(func(_ string, done, _ uint64) {
		if done == wire.ChunkSize {
			close(firstChunk)
		}
	})

	outDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := sc.Download(ctx, got, 0, outDir)
		result <- err
	}()

	select {
	case <-firstChunk:
	case <-time.After(30 * time.Second):
		t.Fatal("the first chunk never arrived")
	}
	time.Sleep(200 * time.Millisecond) // now blocked reading chunk 1
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Download returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Download did not return after its context was cancelled; Ctrl-C would be swallowed")
	}

	start := time.Now()
	closeAll()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("closing an interrupted session took %v; it waited on a sender that will never answer", d)
	}

	part, err := dropfs.OpenPart(outDir, &got.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer part.Close()
	if !part.Have(0) || len(part.Missing()) != 3 {
		t.Errorf("after the interrupt, have chunk 0 = %v with %d missing; want true with 3 missing",
			part.Have(0), len(part.Missing()))
	}
}
