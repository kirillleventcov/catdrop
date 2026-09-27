// Package session implements catdrop's request/response conversation on top of
// the wire framing: the server side that serves a manifest and file ranges,
// and the client side that drives a transfer.
package session

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// helloFailDelay is how long the server waits before answering a bad HELLO.
//
// The secret comparison is already constant time; this covers everything
// around it, so the time to a rejection carries no information about how much
// of the secret was right.
const helloFailDelay = 250 * time.Millisecond

// ServerConfig configures a Server.
type ServerConfig struct {
	// Listener is the transport to accept on. Required.
	Listener transport.Listener

	// Secret authenticates clients inside the tunnel. Required.
	//
	// It is the weakest of the three binding mechanisms on its own: it
	// protects content but not the server's existence, because an
	// unauthorised peer still completes the transport handshake before being
	// rejected here. It exists as the check that always runs, with the
	// allowlist lock layered above it.
	Secret [wire.SecretSize]byte

	// Manifest is what this session offers or accepts. Required.
	Manifest *wire.Manifest

	// Sources are the local files behind Manifest.Files, index-aligned.
	// Required in send mode.
	Sources []dropfs.Source

	// OutDir is where received files are written. Required in receive mode.
	OutDir string

	// Lock enables lock-after-first-contact: the first peer to present a
	// valid secret is pinned, and every later handshake from anyone else is
	// dropped at the transport.
	Lock bool

	// Logf receives operational messages.
	Logf func(format string, args ...any)

	// OnComplete, if non-nil, is called once after the whole manifest has
	// been served (send mode) or fully received (receive mode).
	OnComplete func()
}

// Server serves one catdrop session.
type Server struct {
	cfg ServerConfig

	mu sync.Mutex
	// pinned is the peer this session is bound to, once one has presented a
	// valid secret.
	pinned transport.PeerID
	// pinAttempted records that the binding decision has already been made,
	// so it is made exactly once even when there was nothing to pin to.
	pinAttempted bool
	// transportLocked records whether the allowlist lock actually engaged.
	// When it did not, pinned is enforced here in the application instead,
	// which is strictly weaker; see AllowOnly's fallback.
	transportLocked bool
	// served tracks which chunks have gone out, per file, for OnComplete.
	served   []map[int]bool
	done     bool
	received map[string]bool
}

// NewServer validates cfg and returns a Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Listener == nil {
		return nil, errors.New("session: Listener is required")
	}
	if cfg.Manifest == nil {
		return nil, errors.New("session: Manifest is required")
	}
	if err := cfg.Manifest.Validate(); err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	switch cfg.Manifest.Mode {
	case wire.ModeSend:
		if len(cfg.Sources) != len(cfg.Manifest.Files) {
			return nil, errors.New("session: Sources must be index-aligned with Manifest.Files")
		}
	case wire.ModeReceive:
		if cfg.OutDir == "" {
			return nil, errors.New("session: OutDir is required in receive mode")
		}
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	s := &Server{cfg: cfg, received: map[string]bool{}}
	s.served = make([]map[int]bool, len(cfg.Manifest.Files))
	for i := range s.served {
		s.served[i] = map[int]bool{}
	}
	return s, nil
}

// Serve accepts connections until ctx is cancelled or the listener closes.
func (s *Server) Serve(ctx context.Context) error {
	for {
		c, err := s.cfg.Listener.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		go func() {
			defer c.Close()
			if err := s.handle(ctx, c); err != nil && !isBenignClose(err) {
				s.cfg.Logf("connection from %s ended: %v", c.PeerID(), err)
			}
		}()
	}
}

func isBenignClose(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, context.Canceled)
}

// handle runs one connection's conversation.
func (s *Server) handle(ctx context.Context, c transport.Conn) error {
	r := wire.NewReader(c)
	w := wire.NewWriter(c)

	if err := s.doHello(r, w, c); err != nil {
		return err
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		t, p, err := r.ReadFrame()
		if err != nil {
			return err
		}
		switch t {
		case wire.TypeManifest:
			b, err := s.cfg.Manifest.Encode()
			if err != nil {
				return writeErr(w, "manifest unavailable")
			}
			if err := w.WriteFrame(wire.TypeManifestRes, b); err != nil {
				return err
			}
		case wire.TypeGet:
			g, err := wire.DecodeGet(p)
			if err != nil {
				return err
			}
			if err := s.serveGet(w, g); err != nil {
				return err
			}
		case wire.TypePutBegin, wire.TypePutData, wire.TypePutEnd:
			if err := s.servePut(r, w, t, p); err != nil {
				return err
			}
		case wire.TypeHello:
			return fmt.Errorf("%w: duplicate HELLO", wire.ErrProtocol)
		default:
			return fmt.Errorf("%w: unexpected frame %v", wire.ErrProtocol, t)
		}
	}
}

// doHello runs the mandatory first exchange.
func (s *Server) doHello(r *wire.Reader, w *wire.Writer, c transport.Conn) error {
	t, p, err := r.ReadFrame()
	if err != nil {
		return err
	}
	if t != wire.TypeHello {
		// Every other frame type is rejected until HELLO succeeds, and the
		// connection closes rather than negotiating.
		return fmt.Errorf("%w: first frame was %v, want HELLO", wire.ErrProtocol, t)
	}
	h, err := wire.DecodeHello(p)
	if err != nil {
		return err
	}

	ok := h.Version == wire.Version &&
		subtle.ConstantTimeCompare(h.Secret[:], s.cfg.Secret[:]) == 1
	if ok {
		ok = s.authorize(c, h)
	}
	if !ok {
		time.Sleep(helloFailDelay)
		writeErr(w, "unauthorized")
		return errors.New("session: rejected HELLO")
	}
	return w.WriteFrame(wire.TypeOK, nil)
}

// authorize decides whether this peer may proceed and, on the first valid
// HELLO, binds the session to it.
func (s *Server) authorize(c transport.Conn, h wire.Hello) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pinAttempted {
		if s.pinned == "" {
			// Nothing was ever pinned, so the session secret is the only
			// check there is. Content stays protected; the server's
			// existence does not.
			return true
		}
		// Already bound. When the transport lock engaged this is belt and
		// braces, because nobody else can even handshake. When it did not,
		// this check is the only thing enforcing the binding.
		return c.PeerID() == s.pinned
	}
	if !s.cfg.Lock {
		return true
	}

	s.pinAttempted = true
	s.pinned = c.PeerID()
	if s.pinned == "" {
		// The transport could not say who this is, so there is nothing to
		// bind to and no amount of retrying will change that. Say so once,
		// rather than silently re-deciding on every connection and leaving
		// the invitation effectively unbound.
		s.cfg.Logf("WARNING: the transport supplied no peer identity for this connection, " +
			"so this invitation is NOT bound to one recipient. Anyone holding the " +
			"invitation can use it until this process exits.")
		return true
	}

	// Prefer the transport-level lock. It stops unauthorised peers at the
	// handshake, before any WireGuard peer is configured, which also closes
	// the memory-growth path: a rejected peer never enters the server's
	// never-pruned peer map.
	pk, err := transport.PeerKeyFromRaw(h.PeerKey)
	switch {
	case err != nil || len(h.PeerKey) == 0:
		s.cfg.Logf("WARNING: peer sent no usable identity; falling back to pinning %s "+
			"in the application only. The invitation is still bound to one peer, but "+
			"anyone holding the token can still complete the transport handshake and "+
			"grow this process's peer map. --expire is the only bound on that.", s.pinned)
	case !c.VerifyPeerKey(pk):
		// The claim did not recompute to the address the transport delivered
		// from. Either a bug or a peer trying to have someone else pinned.
		s.cfg.Logf("WARNING: peer %s claimed an identity that does not match its "+
			"source address; ignoring the claim and pinning the address only", s.pinned)
	default:
		if err := s.cfg.Listener.AllowOnly(pk); err != nil {
			s.cfg.Logf("WARNING: could not lock the transport allowlist (%v); "+
				"falling back to pinning %s in the application only", err, s.pinned)
		} else {
			s.transportLocked = true
			s.cfg.Logf("bound this invitation to the first client; " +
				"further clients are dropped at the handshake")
		}
	}
	return true
}

func writeErr(w *wire.Writer, msg string) error {
	return w.WriteFrame(wire.TypeErr, []byte(msg))
}

// serveGet streams a byte range as DATA frames followed by END.
//
// Frames never cross a chunk boundary, so a chunk-aligned GET produces one
// DATA frame per chunk in order. That is what lets the client verify each
// chunk against the manifest as it arrives instead of buffering the whole
// range.
func (s *Server) serveGet(w *wire.Writer, g wire.Get) error {
	if s.cfg.Manifest.Mode != wire.ModeSend {
		return writeErr(w, "this session does not offer files")
	}
	if int(g.FileIndex) >= len(s.cfg.Manifest.Files) {
		return writeErr(w, "no such file")
	}
	f := &s.cfg.Manifest.Files[g.FileIndex]
	src := s.cfg.Sources[g.FileIndex]

	if g.Offset > f.Size || g.Length > f.Size-g.Offset {
		return writeErr(w, "requested range is outside the file")
	}
	if g.Length == 0 {
		return w.WriteFrame(wire.TypeEnd, nil)
	}

	fh, err := os.Open(src.Path)
	if err != nil {
		s.cfg.Logf("opening %s: %v", src.Path, err)
		return writeErr(w, "file unavailable")
	}
	defer fh.Close()

	buf := make([]byte, wire.MaxDataFrame)
	off, remaining := g.Offset, g.Length
	for remaining > 0 {
		// Stop at the next chunk boundary so frames stay chunk-aligned.
		toEdge := f.ChunkSize - (off % f.ChunkSize)
		n := min(remaining, toEdge, uint64(wire.MaxDataFrame))

		if _, err := fh.ReadAt(buf[:n], int64(off)); err != nil {
			// The file changed under us mid-transfer. The client would fail
			// its chunk hash check anyway; say so rather than send garbage.
			s.cfg.Logf("reading %s at %d: %v", src.Path, off, err)
			return writeErr(w, "file changed while being sent")
		}
		if err := w.WriteFrame(wire.TypeData, buf[:n]); err != nil {
			return err
		}
		s.markServed(int(g.FileIndex), f, off, n)
		off += n
		remaining -= n
	}
	return w.WriteFrame(wire.TypeEnd, nil)
}

// markServed records that a byte range went out, and fires OnComplete once
// every chunk of every file has.
func (s *Server) markServed(fi int, f *wire.File, off, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	first := int(off / f.ChunkSize)
	last := int((off + n - 1) / f.ChunkSize)
	for i := first; i <= last; i++ {
		s.served[fi][i] = true
	}
	for i := range s.cfg.Manifest.Files {
		if len(s.served[i]) < s.cfg.Manifest.Files[i].NumChunks() {
			return
		}
	}
	s.done = true
	if s.cfg.OnComplete != nil {
		go s.cfg.OnComplete()
	}
}

// TransportLocked reports whether the allowlist lock actually engaged.
func (s *Server) TransportLocked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transportLocked
}
