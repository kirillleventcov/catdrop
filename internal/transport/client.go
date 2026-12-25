package transport

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

// ClientOptions configures NewClient.
type ClientOptions struct {
	// Token is the server's bearer capability. Required.
	Token Token

	// Identity, if non-nil, gives the client a stable identity so a server
	// can allowlist it ahead of time and so a resumed session is recognised
	// after the server has locked its allowlist.
	//
	// If nil, a fresh ephemeral identity is generated. That is fine for a
	// one-shot transfer but means a reconnect arrives as a stranger, which a
	// locked server drops silently.
	Identity *ClientIdentity

	// Verbose enables tailcat's own logging, which writes peer keys and
	// endpoint addresses.
	Verbose bool

	// Logf receives log output when Verbose is set.
	Logf func(format string, args ...any)
}

// ClientIdentity is a client's persistent node identity.
//
// Unlike a server Identity it carries no relay: a client learns the relay
// from the token it dials.
type ClientIdentity struct {
	priv key.NodePrivate
}

// NewClientIdentity returns a fresh client identity.
func NewClientIdentity() *ClientIdentity { return &ClientIdentity{priv: key.NewNode()} }

// PeerKey returns the identity's public half, which a sender puts in its
// allowlist to bind an invitation to this client in advance.
func (id *ClientIdentity) PeerKey() PeerKey { return peerKeyOf(id.priv.Public()) }

// MarshalText serializes the identity for persistence. It is secret material:
// store it with 0600 permissions.
func (id *ClientIdentity) MarshalText() ([]byte, error) { return id.priv.MarshalText() }

// UnmarshalText restores an identity written by MarshalText.
func (id *ClientIdentity) UnmarshalText(b []byte) error { return id.priv.UnmarshalText(b) }

// ForInvitation returns the identity to present for one invitation, derived
// from id, the invitation's token and its session secret.
//
// A relay sees the key each client connects with. A client that used one key
// for everything would let the relay tell that sessions for different
// invitations share a recipient, even with a proxy hiding the recipient's
// address. The derived key differs for every invitation, yet is the same on
// every reconnect for one invitation, as a sender that has locked its
// allowlist requires for resume.
//
// It is the wrong key for an invitation whose sender admits only id's own
// key, given in advance (catdrop send --allow): that sender drops any other key
// silently.
func (id *ClientIdentity) ForInvitation(t Token, secret []byte) (*ClientIdentity, error) {
	priv := id.priv.Raw32()
	k, err := hkdf.Key(sha256.New, priv[:], secret, "catdrop per-invitation client key v1\x00"+string(t), 32)
	if err != nil {
		return nil, fmt.Errorf("transport: deriving a client key: %w", err)
	}
	// Clamp it as a Curve25519 private key, as key.NewNode does.
	k[0] &= 248
	k[31] = (k[31] & 127) | 64
	out := &ClientIdentity{}
	if err := out.UnmarshalText([]byte("privkey:" + hex.EncodeToString(k))); err != nil {
		return nil, fmt.Errorf("transport: deriving a client key: %w", err)
	}
	return out, nil
}

// closeFlush is how long Close lets the client's own TCP stack keep running
// after the stream was closed, before the WireGuard engine is torn down.
//
// This exists because of a real race, reproduced in the end-to-end tests.
// The whole TCP stack runs inside this process. When the stream is closed
// the netstack still has segments queued for transmission -- typically the
// ACK of the server's FIN -- and tearing the engine down at that instant
// discards them. The server then sits in LAST-ACK retransmitting its FIN,
// and its own drain waits out the full timeout instead of returning at
// once. tailcat exposes DrainTCP for the server side only, so the client
// has no way to observe its endpoint reaching a quiescent state; a short,
// bounded grace after the last close is the practical substitute. A single
// millisecond was enough in testing; the value here is generous because
// the cost is paid once per process, at exit.
const closeFlush = 250 * time.Millisecond

type tcClient struct {
	cl   *tailcat.Client
	priv key.NodePrivate

	mu       sync.Mutex
	conn     *flushConn // the dialed stream, nil until Dial
	closedAt time.Time  // when conn was closed; zero while it is open
}

// NewClient creates a client for one stream to one server.
//
// Nothing touches the network until Dial: tailcat brings its stack up lazily.
func NewClient(opts ClientOptions) (Client, error) {
	if opts.Token == "" {
		return nil, errors.New("transport: ClientOptions.Token is required")
	}
	priv := key.NewNode()
	if opts.Identity != nil {
		priv = opts.Identity.priv
	}
	logf := logger.Discard
	if opts.Verbose && opts.Logf != nil {
		logf = logger.Logf(opts.Logf)
	}
	token := opts.Token
	if p := noteStarted(); p != nil {
		var err error
		if token, err = viaToken(p, token); err != nil {
			return nil, err
		}
	}
	return &tcClient{
		priv: priv,
		cl: &tailcat.Client{
			Server: tailcat.ConnBlob(token),
			Key:    priv,
			Logf:   logf,
			// DERPMapURL is deliberately unset. catdrop's tokens always embed an
			// explicit relay region, so a client never fetches a DERP map and
			// so never contacts Tailscale. A token that did not embed one
			// would fail here rather than quietly phoning home.
		},
	}, nil
}

func (c *tcClient) PeerKey() PeerKey { return peerKeyOf(c.priv.Public()) }

func (c *tcClient) Dial(ctx context.Context, port uint16) (net.Conn, error) {
	if err := c.handshake(ctx); err != nil {
		return nil, err
	}
	conn, err := c.cl.DialTCPPort(ctx, port)
	if err != nil {
		return nil, fmt.Errorf("transport: dialing port %d: %w", port, err)
	}
	fc := &flushConn{Conn: conn, onClose: c.noteClosed}
	c.mu.Lock()
	c.conn = fc
	c.mu.Unlock()
	return fc, nil
}

func (c *tcClient) noteClosed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closedAt.IsZero() {
		c.closedAt = time.Now()
	}
}

// handshake retries the meow/meowed exchange until it succeeds or ctx
// expires. The first attempts can be lost while either side's relay
// connection is still coming up, so a single try produces spurious failures.
//
// A server that has locked its allowlist to someone else is also silent, so
// this is exactly what a rejected client experiences: a timeout, with no way
// to tell "wrong peer" from "no server there". That indistinguishability is
// the point of the transport-level lock, not a diagnostic gap to fix.
//
// It asks often. A sender is not on its relay for the first few seconds after
// it starts, and what is sent to it before then is simply lost, so someone
// quick to open an invitation loses the first tries. Asking again costs one
// small packet, the sender treats a repeat as the same question, and an
// answer to an earlier one still counts: a slow route is not cut short.
func (c *tcClient) handshake(ctx context.Context) error {
	const again = time.Second
	var lastErr error
	for {
		actx, cancel := context.WithTimeout(ctx, again)
		_, err := c.cl.Ping(actx)
		if err != nil {
			// It can also fail at once, with a full queue say.
			<-actx.Done()
		}
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return fmt.Errorf("transport: no response from server (it may have exited, "+
				"or locked its allowlist to a different client): %w", lastErr)
		}
	}
}

// Close shuts the client down.
//
// If a stream was dialed, it is closed first (in case the caller did not),
// and the engine stays up for closeFlush after that close so the stream's
// final segments actually leave this process. See closeFlush for why.
func (c *tcClient) Close() error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()

	if conn != nil {
		conn.Close() // no-op if already closed; records closedAt otherwise
		c.mu.Lock()
		closedAt := c.closedAt
		c.mu.Unlock()
		if wait := closeFlush - time.Since(closedAt); wait > 0 {
			time.Sleep(wait)
		}
	}
	return c.cl.Close()
}

// flushConn is the dialed stream, wrapped so the client learns when it was
// closed. Everything else is forwarded, including the half-close that the
// session layer relies on.
type flushConn struct {
	net.Conn
	onClose   func()
	closeOnce sync.Once
}

func (f *flushConn) CloseWrite() error {
	if cw, ok := f.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.New("transport: connection does not support half-close")
}

func (f *flushConn) Close() error {
	err := f.Conn.Close()
	f.closeOnce.Do(f.onClose)
	return err
}

// addrPortOf extracts a netip.AddrPort from a net.Addr.
func addrPortOf(a net.Addr) (netip.AddrPort, error) {
	if a == nil {
		return netip.AddrPort{}, errors.New("transport: nil address")
	}
	if ta, ok := a.(*net.TCPAddr); ok {
		if ap := ta.AddrPort(); ap.Addr().IsValid() {
			return ap, nil
		}
	}
	return netip.ParseAddrPort(a.String())
}
