package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// Progress reports transfer progress. done and total are byte counts.
type Progress func(file string, done, total uint64)

// ClientConfig configures a Client.
type ClientConfig struct {
	// Conn is the open stream to the server. Required.
	Conn net.Conn

	// Secret authenticates this client inside the tunnel. Required.
	Secret [wire.SecretSize]byte

	// PeerKey is this client's own transport identity, sent in HELLO so the
	// server can bind the invitation to it at the transport level. Empty
	// means the server falls back to a weaker application-level pin.
	PeerKey transport.PeerKey

	// Logf receives operational messages.
	Logf func(format string, args ...any)

	// OnProgress, if non-nil, is called as bytes arrive or depart.
	OnProgress Progress
}

// Client drives one session from the client side.
type Client struct {
	cfg ClientConfig
	r   *wire.Reader
	w   *wire.Writer

	// abandoned records that a request was cut off midway, which leaves the
	// stream out of step with the server: frames are still in flight that no
	// later request could read past. Close then has nothing to wait for.
	abandoned bool
}

// NewClient performs the HELLO exchange and returns a ready Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.Conn == nil {
		return nil, errors.New("session: Conn is required")
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	c := &Client{
		cfg: cfg,
		r:   wire.NewReader(cfg.Conn),
		w:   wire.NewWriter(cfg.Conn),
	}
	if err := c.hello(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Client) hello() error {
	h := wire.Hello{Version: wire.Version, Secret: c.cfg.Secret}
	if c.cfg.PeerKey != "" {
		raw, err := c.cfg.PeerKey.Raw()
		if err != nil {
			return fmt.Errorf("session: encoding own identity: %w", err)
		}
		h.PeerKey = raw
	}
	if err := c.w.WriteFrame(wire.TypeHello, wire.EncodeHello(h)); err != nil {
		return err
	}
	t, p, err := c.r.ReadFrame()
	if err != nil {
		return fmt.Errorf("session: no reply to HELLO: %w", err)
	}
	switch t {
	case wire.TypeOK:
		return nil
	case wire.TypeErr:
		return fmt.Errorf("session: server rejected this invitation: %s", Printable(string(p)))
	default:
		return fmt.Errorf("%w: reply to HELLO was %v", wire.ErrProtocol, t)
	}
}

// Manifest fetches the session manifest.
func (c *Client) Manifest() (*wire.Manifest, error) {
	if err := c.w.WriteFrame(wire.TypeManifest, nil); err != nil {
		return nil, err
	}
	t, p, err := c.r.ReadFrame()
	if err != nil {
		return nil, err
	}
	switch t {
	case wire.TypeManifestRes:
		return wire.DecodeManifest(p)
	case wire.TypeErr:
		return nil, fmt.Errorf("session: server refused the manifest: %s", Printable(string(p)))
	default:
		return nil, fmt.Errorf("%w: reply to MANIFEST was %v", wire.ErrProtocol, t)
	}
}

// Download fetches file index fi into dir, resuming from any .part file
// already there, and returns the final path.
//
// It returns ctx's error promptly once ctx is done, even while a read is
// blocked on a stalled relay, and what arrived until then stays on disk for
// a later Download to resume from.
func (c *Client) Download(ctx context.Context, m *wire.Manifest, fi int, dir string) (string, error) {
	stop := c.cancelOn(ctx)
	defer stop()
	path, err := c.download(ctx, m, fi, dir)
	return path, c.stopped(ctx, err)
}

func (c *Client) download(ctx context.Context, m *wire.Manifest, fi int, dir string) (string, error) {
	if m.Mode != wire.ModeSend {
		return "", errors.New("session: this session does not offer files")
	}
	if fi < 0 || fi >= len(m.Files) {
		return "", fmt.Errorf("session: no file at index %d", fi)
	}
	f := &m.Files[fi]

	part, err := dropfs.OpenPart(dir, f)
	if err != nil {
		return "", err
	}
	defer part.Close()

	if have := part.BytesHave(); have > 0 {
		c.cfg.Logf("resuming %q: %s of %s already on disk", f.Name, humanBytes(have), humanBytes(f.Size))
	}
	c.report(f.Name, part.BytesHave(), f.Size)

	// Ask for contiguous runs of missing chunks, so one round trip covers as
	// much as possible. A per-chunk request would cap throughput at one MiB
	// per round trip, which over a relay is far below the link's capacity.
	for _, run := range runsOf(part.Missing()) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err := c.fetchRun(ctx, f, fi, part, run); err != nil {
			return "", err
		}
		if err := part.Sync(); err != nil {
			return "", err
		}
		c.report(f.Name, part.BytesHave(), f.Size)
	}

	if !part.Complete() {
		return "", fmt.Errorf("session: %q is still incomplete after the transfer", f.Name)
	}
	return part.Finish()
}

// chunkRun is a contiguous span of chunk indices.
type chunkRun struct{ first, last int }

// runsOf collapses a sorted index list into contiguous runs.
func runsOf(idx []int) []chunkRun {
	var out []chunkRun
	for i := 0; i < len(idx); {
		j := i
		for j+1 < len(idx) && idx[j+1] == idx[j]+1 {
			j++
		}
		out = append(out, chunkRun{idx[i], idx[j]})
		i = j + 1
	}
	return out
}

// fetchRun issues one GET for a run of chunks and consumes the DATA frames.
func (c *Client) fetchRun(ctx context.Context, f *wire.File, fi int, part *dropfs.Part, run chunkRun) error {
	off, _ := f.ChunkRange(run.first)
	lastOff, lastLen := f.ChunkRange(run.last)
	length := lastOff + lastLen - off

	if err := c.w.WriteFrame(wire.TypeGet, wire.EncodeGet(wire.Get{
		FileIndex: uint32(fi),
		Offset:    off,
		Length:    length,
	})); err != nil {
		return err
	}

	// The server splits DATA frames on chunk boundaries, so each frame in a
	// chunk-aligned GET is exactly one chunk, in order.
	next := run.first
	for {
		t, p, err := c.r.ReadFrame()
		if err != nil {
			return err
		}
		switch t {
		case wire.TypeData:
			if next > run.last {
				return fmt.Errorf("%w: server sent more data than requested", wire.ErrProtocol)
			}
			if err := part.WriteChunk(next, p); err != nil {
				return err
			}
			c.report(f.Name, part.BytesHave(), f.Size)
			next++
			// A run is usually the whole rest of the file, so this is the
			// only place a cancellation is noticed while data still flows.
			// The chunk just written is kept.
			if err := ctx.Err(); err != nil {
				return err
			}
		case wire.TypeEnd:
			if next != run.last+1 {
				return fmt.Errorf("%w: server ended after %d of %d chunks",
					wire.ErrProtocol, next-run.first, run.last-run.first+1)
			}
			return nil
		case wire.TypeErr:
			return fmt.Errorf("session: server refused the range: %s", Printable(string(p)))
		default:
			return fmt.Errorf("%w: unexpected %v during a GET", wire.ErrProtocol, t)
		}
	}
}

// Upload sends a local file to a server running in receive mode, announced
// as name: a slash-separated relative path such as "photos/a.jpg", which the
// server files under its output directory. An empty name announces the
// file's base name.
//
// Like Download, it returns ctx's error promptly once ctx is done, even while
// a write is blocked. The server discards a partial upload.
func (c *Client) Upload(ctx context.Context, path, name string) error {
	stop := c.cancelOn(ctx)
	defer stop()
	return c.stopped(ctx, c.upload(ctx, path, name))
}

func (c *Client) upload(ctx context.Context, path, name string) error {
	fh, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	defer fh.Close()

	fi, err := fh.Stat()
	if err != nil {
		return fmt.Errorf("session: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("session: %s is not a regular file", path)
	}
	if name == "" {
		name = fi.Name()
	}
	// The server sanitises the name too. Doing it here as well means a name
	// it would refuse or rewrite fails, or shows, before any byte is sent.
	name, err = dropfs.SafePath(name)
	if err != nil {
		return err
	}
	size := uint64(fi.Size())

	if err := c.w.WriteFrame(wire.TypePutBegin, wire.EncodePutBegin(wire.PutBegin{
		Name: name,
		Size: size,
	})); err != nil {
		return err
	}

	buf := make([]byte, wire.MaxDataFrame)
	var sent uint64
	for sent < size {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, err := io.ReadFull(fh, buf[:min(uint64(len(buf)), size-sent)])
		if n > 0 {
			if err := c.w.WriteFrame(wire.TypePutData, buf[:n]); err != nil {
				return err
			}
			sent += uint64(n)
			c.report(name, sent, size)
		}
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("session: reading %s: %w", path, err)
		}
	}
	if sent != size {
		// The file shrank while we were reading it. Say so rather than send a
		// PUT_END the server will reject as short.
		return fmt.Errorf("session: %s changed size while being sent (%d of %d bytes)", path, sent, size)
	}

	if err := c.w.WriteFrame(wire.TypePutEnd, nil); err != nil {
		return err
	}
	t, p, err := c.r.ReadFrame()
	if err != nil {
		return fmt.Errorf("session: no reply to PUT_END: %w", err)
	}
	switch t {
	case wire.TypeOK:
		return nil
	case wire.TypeErr:
		return fmt.Errorf("session: server rejected the upload: %s", Printable(string(p)))
	default:
		return fmt.Errorf("%w: reply to PUT_END was %v", wire.ErrProtocol, t)
	}
}

// expired is a deadline that has already passed.
var expired = time.Unix(1, 0)

// cancelOn makes any read or write blocked on the connection return as soon
// as ctx is done, and returns a func that stops watching.
//
// Checking ctx between frames is not enough on its own. A GET is answered by
// one long run of DATA frames, which for a fresh download is the whole file,
// and a relay that stalls leaves the read blocked with no deadline at all:
// Ctrl-C would be caught and then do nothing. An expired deadline is what
// unblocks it, and stopped then reports ctx's error instead of the timeout.
func (c *Client) cancelOn(ctx context.Context) func() bool {
	return context.AfterFunc(ctx, func() { c.cfg.Conn.SetDeadline(expired) })
}

// stopped returns ctx's error in place of err when ctx ended the request, and
// marks the stream abandoned.
func (c *Client) stopped(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		c.abandoned = true
		return ctx.Err()
	}
	return err
}

func (c *Client) report(name string, done, total uint64) {
	if c.cfg.OnProgress != nil {
		c.cfg.OnProgress(name, done, total)
	}
}

// Done tells the server this client is finished: it has every file it came
// for, verified, or has uploaded all it meant to. A sender waiting for its
// recipients to have everything waits for this.
//
// Call it once, before Close. The server does not answer, and a failure to
// say it costs only the sender some waiting, so callers may ignore the error.
func (c *Client) Done() error {
	if c.abandoned {
		return errors.New("session: the stream was abandoned mid-request")
	}
	return c.w.WriteFrame(wire.TypeDone, nil)
}

// closeLinger bounds how long Close waits for the server to close its side.
const closeLinger = 5 * time.Second

// Close ends the session cleanly: half-close, wait for the server's own
// close, then tear the connection down.
//
// The wait is not politeness. The caller closes the whole transport right
// after this returns, which destroys the netstack that still has to transmit
// this connection's FIN. Reading to EOF first confirms the server saw the
// half-close and closed in response, which is the same acknowledgement the
// sender's Drain is waiting for. Skipping it leaves the sender blocked until
// its drain timeout on every single transfer.
//
// A stream abandoned mid-request is closed at once instead. The server is
// still writing the rest of a GET that nobody will read, so waiting for its
// close would only add closeLinger to every interrupted transfer, and the
// server learns of the close from its next write either way.
func (c *Client) Close() error {
	if c.abandoned {
		return c.cfg.Conn.Close()
	}
	if cw, ok := c.cfg.Conn.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err == nil {
			if d, ok := c.cfg.Conn.(interface{ SetReadDeadline(time.Time) error }); ok {
				d.SetReadDeadline(time.Now().Add(closeLinger))
			}
			// Discard whatever is still in flight until the server's own
			// close arrives. Errors here are expected and ignored: the
			// deadline above is the only thing that must hold.
			io.Copy(io.Discard, c.cfg.Conn)
		}
	}
	return c.cfg.Conn.Close()
}

// SetProgress installs a progress callback after construction, so a caller
// can show the manifest before deciding whether to start.
func (c *Client) SetProgress(p Progress) { c.cfg.OnProgress = p }
