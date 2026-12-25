package session

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/wire"
)

func manifestOf(f *wire.File) *wire.Manifest {
	return &wire.Manifest{V: wire.ManifestVersion, Mode: wire.ModeSend, Files: []wire.File{*f}, TotalSize: f.Size}
}

// TestSilenceIsALostConnection is a sender whose computer went to sleep in the
// middle of a file. Nothing closes the connection, so only the silence can
// end the wait.
func TestSilenceIsALostConnection(t *testing.T) {
	f, data := testFile(3)
	conn := stallingServer(t, func(r *wire.Reader, w *wire.Writer) {
		r.ReadFrame() // the GET
		w.WriteFrame(wire.TypeData, data[0])
	})
	sc, err := NewClient(ClientConfig{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	sc.conn.limit, sc.conn.notice = 400*time.Millisecond, 100*time.Millisecond
	var stalls atomic.Int32
	sc.SetStall(func() { stalls.Add(1) })

	began := time.Now()
	if _, err := sc.Download(context.Background(), manifestOf(f), 0, t.TempDir()); err == nil {
		t.Fatal("Download succeeded with two chunks missing")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("it took %v to notice", took)
	}
	if lost, closed := sc.Lost(); !lost || closed {
		t.Errorf("Lost() = %v, %v, want a lost connection nobody closed", lost, closed)
	}
	if n := stalls.Load(); n != 1 {
		t.Errorf("OnStall was called %d times, want once", n)
	}
}

// TestSlowIsNotLost is a line on which one chunk takes far longer than the
// limit on silence. What arrives has to show, and must not be given up on.
func TestSlowIsNotLost(t *testing.T) {
	f, data := testFile(1)
	const parts = 8
	conn := stallingServer(t, func(r *wire.Reader, w *wire.Writer) {})
	sc, err := NewClient(ClientConfig{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	// A second server end that writes one DATA frame in pieces.
	cli, srv := pipe(t)
	sc.conn.Conn = cli
	sc.conn.limit = 250 * time.Millisecond
	go func() {
		wire.NewReader(srv).ReadFrame() // the GET
		var frame frameBuffer
		wire.NewWriter(&frame).WriteFrame(wire.TypeData, data[0])
		for i := range parts {
			time.Sleep(60 * time.Millisecond)
			srv.Write(frame[len(frame)*i/parts : len(frame)*(i+1)/parts])
		}
		wire.NewWriter(srv).WriteFrame(wire.TypeEnd, nil)
	}()

	var seen []uint64
	sc.SetProgress(func(_ string, done, _ uint64) { seen = append(seen, done) })
	if _, err := sc.Download(context.Background(), manifestOf(f), 0, t.TempDir()); err != nil {
		t.Fatalf("a slow download was given up on: %v", err)
	}
	partial := 0
	for i, n := range seen {
		if n > 0 && n < f.Size {
			partial++
		}
		if i > 0 && n < seen[i-1] {
			t.Errorf("progress went back from %d to %d", seen[i-1], n)
		}
	}
	if partial < parts/2 {
		t.Errorf("only %d reports from inside the chunk: %v", partial, seen)
	}
}

// TestEarlyRefusalIsHeard is an inbox whose disk is full: it says so at once,
// and closes while the client is still writing.
func TestEarlyRefusalIsHeard(t *testing.T) {
	conn := stallingServer(t, func(r *wire.Reader, w *wire.Writer) {})
	sc, err := NewClient(ClientConfig{Conn: conn})
	if err != nil {
		t.Fatal(err)
	}
	cli, srv := tcpPair(t)
	sc.conn.Conn = cli
	go func() {
		r, w := wire.NewReader(srv), wire.NewWriter(srv)
		r.ReadFrame() // PUT_BEGIN
		r.ReadFrame() // the first PUT_DATA
		w.WriteFrame(wire.TypeErr, []byte("write failed"))
		srv.CloseWrite()
		time.Sleep(200 * time.Millisecond)
		srv.Close()
	}()

	path := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(path, make([]byte, 64<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	err = sc.Upload(context.Background(), path, "")
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Errorf("Upload returned %v, want the server's own reason", err)
	}
	if lost, _ := sc.Lost(); lost {
		t.Error("a refusal counts as a lost connection, so it would be tried again")
	}
}

func pipe(t *testing.T) (cli, srv net.Conn) {
	t.Helper()
	cli, srv = net.Pipe()
	t.Cleanup(func() { cli.Close(); srv.Close() })
	return cli, srv
}

// tcpPair is a connection with buffers, which net.Pipe has none of.
func tcpPair(t *testing.T) (cli, srv *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); s.Close() })
	return c.(*net.TCPConn), s.(*net.TCPConn)
}

type frameBuffer []byte

func (b *frameBuffer) Write(p []byte) (int, error) {
	*b = append(*b, p...)
	return len(p), nil
}
