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
	"net"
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
	// An upload named "photos/a.jpg" lands in OutDir/photos/a.jpg.
	OutDir string

	// Recipients bounds how many peers the invitation serves.
	//
	// 0 means unlimited: nothing is bound, and the session secret is the
	// only check. N >= 1 binds the invitation to the first N distinct peers
	// to present a valid secret. A peer already admitted is always let back
	// in, so a dropped transfer can resume; a new peer after the Nth is
	// refused exactly as a wrong secret is. When the Nth arrives, every
	// later handshake from anyone else is dropped at the transport, provided
	// all N proved their identity; otherwise the limit is enforced here
	// only.
	Recipients int

	// Logf receives operational messages.
	Logf func(format string, args ...any)

	// OnEvent, if non-nil, receives a ServerEvent for each peer admitted,
	// each step of progress, each completion and each disconnect.
	//
	// It runs on the connection's own goroutine, never while the server
	// holds its lock, and that connection's transfer waits for it to return,
	// so it must not block for long. Events about one connection arrive in
	// order; events about different connections may interleave.
	OnEvent func(ServerEvent)
}

// Server serves one catdrop session.
type Server struct {
	cfg ServerConfig

	// totalChunks is the number of chunks in the whole manifest, which a
	// peer must be sent to be done.
	totalChunks int

	// placeMu serialises choosing a received file's final name and renaming
	// it there, so two uploads of the same name on different connections
	// cannot both pick the same free path and have one overwrite the other.
	placeMu sync.Mutex

	mu sync.Mutex
	// peers holds every peer admitted so far. When Recipients is set and the
	// binding still stands, these are the peers the invitation is bound to.
	peers map[transport.PeerID]*peerState
	// keys are the verified transport identities of the bound peers, for
	// the allowlist lock.
	keys []transport.PeerKey
	// open counts each admitted peer's connections.
	open map[transport.PeerID]int
	// unverified records that some bound peer has no verified identity, so
	// the transport lock cannot cover every recipient and is never engaged.
	unverified bool
	// unbound records that the binding was abandoned, because a connection
	// arrived that the transport could not identify.
	unbound bool
	// transportLocked records whether the allowlist lock actually engaged.
	// When it did not, the binding is enforced here in the application
	// instead, which is strictly weaker; see AllowOnly's fallback.
	transportLocked bool
}

// peerState is what the server tracks about one admitted peer.
type peerState struct {
	// served records which chunks of each file this peer has been sent, in
	// send mode, across all its connections.
	served [][]bool
	chunks int    // how many entries of served are set
	bytes  uint64 // their total length
	// done says PeerDone has been reported for this peer.
	done bool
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
	if cfg.Recipients < 0 {
		return nil, errors.New("session: Recipients cannot be negative")
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	s := &Server{cfg: cfg, peers: map[transport.PeerID]*peerState{}, open: map[transport.PeerID]int{}}
	for i := range cfg.Manifest.Files {
		s.totalChunks += cfg.Manifest.Files[i].NumChunks()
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
				s.cfg.Logf("a connection ended early: %v", err)
			}
		}()
	}
}

// isBenignClose reports whether err is a connection ending the way they do:
// the client finished, or stopped part-way, which a reset is. Neither is
// worth a line on the sender's screen.
func isBenignClose(err error) bool {
	// The tunnel's own network stack has its own words for all of this, and
	// what they have in common is where they come from.
	var op *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, os.ErrClosed) || errors.Is(err, context.Canceled) || errors.As(err, &op)
}

// come counts a peer's connections, by one more or one less, and returns how
// many it has now. A peer that lost one and made another can have both for a
// while, until the first is noticed to be dead.
func (s *Server) come(peer transport.PeerID, n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open[peer] += n
	left := s.open[peer]
	if left == 0 {
		delete(s.open, peer)
	}
	return left
}

// handle runs one connection's conversation.
func (s *Server) handle(ctx context.Context, c transport.Conn) (err error) {
	r := wire.NewReader(c)
	w := wire.NewWriter(c)

	first, err := s.doHello(r, w, c)
	if err != nil {
		return err
	}
	peer := c.PeerID()
	if first {
		s.emit(ServerEvent{Kind: PeerAdmitted, Peer: peer})
	}
	var received int
	// How a connection ends says nothing of whether its client finished: one
	// that gave up between two files closes exactly as one that has them
	// all. Only DONE, below, says that.
	s.come(peer, 1)
	defer func() {
		if s.come(peer, -1) == 0 {
			s.emit(ServerEvent{Kind: PeerGone, Peer: peer})
		}
	}()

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
			if err := s.serveGet(peer, w, g); err != nil {
				return err
			}
		case wire.TypePutBegin, wire.TypePutData, wire.TypePutEnd:
			ok, err := s.servePut(peer, r, w, t, p)
			if err != nil {
				return err
			}
			if ok {
				received++
			}
		case wire.TypeDone:
			// The client's own word that it is finished. It is the only
			// one who can know: what was written here may not have
			// arrived, and what it already had was never sent. Lying
			// costs nobody but the liar, whose invitation it is.
			if len(p) != 0 {
				return fmt.Errorf("%w: DONE carries no payload", wire.ErrProtocol)
			}
			if s.cfg.Manifest.Mode == wire.ModeSend || received > 0 {
				s.done(peer)
			}
		case wire.TypeHello:
			return fmt.Errorf("%w: duplicate HELLO", wire.ErrProtocol)
		default:
			return fmt.Errorf("%w: unexpected frame %v", wire.ErrProtocol, t)
		}
	}
}

// emit delivers ev to OnEvent. It must never be called with s.mu held.
func (s *Server) emit(ev ServerEvent) {
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(ev)
	}
}

// doHello runs the mandatory first exchange, and reports whether this is the
// peer's first admission.
func (s *Server) doHello(r *wire.Reader, w *wire.Writer, c transport.Conn) (first bool, err error) {
	t, p, err := r.ReadFrame()
	if err != nil {
		return false, err
	}
	if t != wire.TypeHello {
		// Every other frame type is rejected until HELLO succeeds, and the
		// connection closes rather than negotiating.
		return false, fmt.Errorf("%w: first frame was %v, want HELLO", wire.ErrProtocol, t)
	}
	h, err := wire.DecodeHello(p)
	if err != nil {
		return false, err
	}

	ok := h.Version == wire.Version &&
		subtle.ConstantTimeCompare(h.Secret[:], s.cfg.Secret[:]) == 1
	if ok {
		ok, first = s.authorize(c, h)
	}
	if !ok {
		// A peer turned away because the invitation is already bound gets
		// exactly what a wrong secret gets, so it learns nothing about which.
		time.Sleep(helloFailDelay)
		writeErr(w, "unauthorized")
		return false, errors.New("session: rejected HELLO")
	}
	return first, w.WriteFrame(wire.TypeOK, nil)
}

// authorize decides whether this peer may proceed, binding the session to it
// if the invitation still has room, and reports whether it is new.
func (s *Server) authorize(c transport.Conn, h wire.Hello) (ok, first bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := c.PeerID()
	if _, ok := s.peers[id]; ok {
		// Admitted before: a reconnect, or a resume after a dropped
		// connection. When the transport lock engaged, nobody else could
		// have got this far anyway.
		return true, false
	}
	n := s.cfg.Recipients
	if n == 0 || s.unbound {
		// Nothing is bound, so the session secret is the only check there
		// is. Content stays protected; the server's existence does not.
		s.admitLocked(id)
		return true, true
	}
	if len(s.peers) >= n {
		// Bound and full. When the transport lock engaged this is belt and
		// braces, because nobody else can even handshake. When it did not,
		// this check is the only thing enforcing the binding.
		s.cfg.Logf("refusing %s: this invitation is already bound to %s", id, recipients(n))
		return false, false
	}
	s.admitLocked(id)
	if id == "" {
		// The transport could not say who this is, so there is nothing to
		// bind to and no amount of retrying will change that. Say so once,
		// rather than silently re-deciding on every connection and leaving
		// the invitation effectively unbound.
		s.unbound = true
		s.cfg.Logf("WARNING: the transport supplied no peer identity for this connection, "+
			"so this invitation is NOT bound to %s. Anyone holding the "+
			"invitation can use it until this process exits.", recipients(n))
		return true, true
	}

	// Prefer the transport-level lock. It stops unauthorised peers at the
	// handshake, before any WireGuard peer is configured, which also closes
	// the memory-growth path: a rejected peer never enters the server's
	// never-pruned peer map. It needs every recipient's full identity.
	pk, err := transport.PeerKeyFromRaw(h.PeerKey)
	switch {
	case err != nil || len(h.PeerKey) == 0:
		s.unverified = true
		s.cfg.Logf("WARNING: peer %s sent no usable identity, so the transport lock "+
			"cannot engage; it will be pinned in the application only", id)
	case !c.VerifyPeerKey(pk):
		// The claim did not recompute to the address the transport delivered
		// from. Either a bug or a peer trying to have someone else pinned.
		s.unverified = true
		s.cfg.Logf("WARNING: peer %s claimed an identity that does not match its "+
			"source address; ignoring the claim and pinning the address only", id)
	default:
		s.keys = append(s.keys, pk)
	}
	if len(s.peers) == n {
		s.lockLocked()
	}
	return true, true
}

// admitLocked records a newly admitted peer.
func (s *Server) admitLocked(id transport.PeerID) {
	ps := &peerState{}
	if s.cfg.Manifest.Mode == wire.ModeSend {
		ps.served = make([][]bool, len(s.cfg.Manifest.Files))
		for i := range ps.served {
			ps.served[i] = make([]bool, s.cfg.Manifest.Files[i].NumChunks())
		}
	}
	s.peers[id] = ps
}

// lockLocked engages the transport lock once the last recipient is in, or
// says why it cannot.
func (s *Server) lockLocked() {
	n := s.cfg.Recipients
	if s.unverified {
		s.cfg.Logf("WARNING: falling back to pinning %s in the application only. "+
			"The invitation is still bound, but anyone holding the token can "+
			"still complete the transport handshake and grow this process's peer map. "+
			"--expire is the only bound on that.", recipients(n))
		return
	}
	if err := s.cfg.Listener.AllowOnly(s.keys...); err != nil {
		s.cfg.Logf("WARNING: could not lock the transport allowlist (%v); "+
			"falling back to pinning %s in the application only", err, recipients(n))
		return
	}
	s.transportLocked = true
	s.cfg.Logf("this invitation now belongs to %s; anyone else who tries it is turned away", recipients(n))
}

// recipients phrases a recipient limit for log lines.
func recipients(n int) string {
	if n == 1 {
		return "the first person to open it"
	}
	return fmt.Sprintf("the first %d people to open it", n)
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
func (s *Server) serveGet(peer transport.PeerID, w *wire.Writer, g wire.Get) error {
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
		s.markServed(peer, int(g.FileIndex), f, off, n)
		off += n
		remaining -= n
	}
	return w.WriteFrame(wire.TypeEnd, nil)
}

// done reports peer finished, once.
func (s *Server) done(peer transport.PeerID) {
	s.mu.Lock()
	ps := s.peers[peer]
	if ps == nil || ps.done {
		s.mu.Unlock()
		return
	}
	ps.done = true
	ev := ServerEvent{Kind: PeerDone, Peer: peer, Done: ps.bytes, Total: s.cfg.Manifest.TotalSize}
	s.mu.Unlock()
	s.emit(ev)
}

// markServed records that a DATA frame of n bytes at off went out to peer,
// and reports progress. f nil records nothing.
//
// It does not report the peer done. That a chunk was written here says
// nothing of whether it arrived; the peer says so itself, with DONE.
//
// Only a frame covering a whole chunk counts. Frames never cross a chunk
// boundary, so a chunk is covered exactly when one frame starts at its start
// and is its full length; a peer asking for one byte of each chunk does not
// get to look finished.
func (s *Server) markServed(peer transport.PeerID, fi int, f *wire.File, off, n uint64) {
	if s.cfg.Manifest.Mode != wire.ModeSend {
		return
	}
	s.mu.Lock()
	ps := s.peers[peer]
	if ps == nil {
		s.mu.Unlock()
		return
	}
	progressed := false
	if f != nil {
		i := int(off / f.ChunkSize)
		if start, length := f.ChunkRange(i); start == off && length == n && !ps.served[fi][i] {
			ps.served[fi][i] = true
			ps.chunks++
			ps.bytes += n
			progressed = true
		}
	}
	progress := ServerEvent{Kind: PeerProgress, Peer: peer, Done: ps.bytes, Total: s.cfg.Manifest.TotalSize}
	s.mu.Unlock()

	if progressed {
		s.emit(progress)
	}
}

// TransportLocked reports whether the allowlist lock actually engaged.
func (s *Server) TransportLocked() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transportLocked
}
