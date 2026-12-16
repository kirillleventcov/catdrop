package session

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// testFile returns a manifest entry of n chunks and the chunks' contents.
func testFile(n int) (*wire.File, [][]byte) {
	f := &wire.File{Name: "f.bin", Size: uint64(n) * wire.ChunkSize, ChunkSize: wire.ChunkSize}
	var data [][]byte
	for i := 0; i < n; i++ {
		b := make([]byte, wire.ChunkSize)
		b[0] = byte(i + 1)
		data = append(data, b)
		f.Chunks = append(f.Chunks, wire.HashChunk(b))
	}
	return f, data
}

// stallingServer answers HELLO and then hands the rest of the conversation to
// serve, which is expected to stop answering at some point. It returns the
// client end, and closes the server end when the test ends.
func stallingServer(t *testing.T, serve func(r *wire.Reader, w *wire.Writer)) net.Conn {
	t.Helper()
	cli, srv := net.Pipe()
	t.Cleanup(func() { srv.Close() })
	go func() {
		r, w := wire.NewReader(srv), wire.NewWriter(srv)
		if _, _, err := r.ReadFrame(); err != nil {
			return
		}
		if err := w.WriteFrame(wire.TypeOK, nil); err != nil {
			return
		}
		serve(r, w)
	}()
	return cli
}

// TestDownloadReturnsWhenCancelledDuringStall is what Ctrl-C does to a
// download whose relay has stopped forwarding. The read is blocked inside one
// long GET with nothing left to arrive, so only an interrupt on the
// connection itself can end it; checking ctx between frames never gets the
// chance. It must return promptly, and keep the chunk that did arrive.
func TestDownloadReturnsWhenCancelledDuringStall(t *testing.T) {
	f, data := testFile(4)
	conn := stallingServer(t, func(r *wire.Reader, w *wire.Writer) {
		if _, _, err := r.ReadFrame(); err != nil { // the GET
			return
		}
		w.WriteFrame(wire.TypeData, data[0])
		// Then nothing more, and no close: a stalled relay.
	})

	sc, err := NewClient(ClientConfig{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	firstChunk := make(chan struct{})
	sc.SetProgress(func(_ string, done, _ uint64) {
		if done == wire.ChunkSize {
			close(firstChunk)
		}
	})

	dir := t.TempDir()
	m := &wire.Manifest{V: wire.ManifestVersion, Mode: wire.ModeSend, Files: []wire.File{*f}, TotalSize: f.Size}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := sc.Download(ctx, m, 0, dir)
		result <- err
	}()

	select {
	case <-firstChunk:
	case <-time.After(5 * time.Second):
		t.Fatal("the first chunk never arrived")
	}
	// Let the download block on the read for the second chunk.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Download returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Download did not return after its context was cancelled; Ctrl-C would be swallowed")
	}

	p, err := dropfs.OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if !p.Have(0) {
		t.Error("the chunk that arrived before the interrupt was not kept")
	}
	if got := len(p.Missing()); got != 3 {
		t.Errorf("%d chunks missing after the interrupt, want 3", got)
	}
}

// TestUploadReturnsWhenCancelledDuringStall is the same for an upload whose
// writes are blocked because the far side has stopped reading.
func TestUploadReturnsWhenCancelledDuringStall(t *testing.T) {
	conn := stallingServer(t, func(*wire.Reader, *wire.Writer) {
		// Stop reading: every write from the client now blocks.
	})
	sc, err := NewClient(ClientConfig{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}

	_, data := testFile(2)
	path := filepath.Join(t.TempDir(), "up.bin")
	if err := os.WriteFile(path, append(data[0], data[1]...), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- sc.Upload(ctx, path, "") }()

	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Upload returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Upload did not return after its context was cancelled")
	}
}
