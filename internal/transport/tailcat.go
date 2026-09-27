package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/tailscale/tailcat"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
	"tailscale.com/wgengine/filter"
)

// Identity is a node identity plus the relay it is pinned to.
//
// Pinning the relay into the identity is what keeps catdrop off Tailscale's
// infrastructure: a token carrying an explicit relay hostname lets both sides
// rendezvous without ever fetching a DERP map, and it survives restarts, so a
// saved identity keeps the same address.
type Identity struct {
	pk *tailcat.PrivateKey
}

// NewIdentity returns a fresh ephemeral identity pinned to the given relay
// hostnames (all alternates within one region).
//
// Ephemeral is the default on purpose. The token is a bearer capability with
// no expiry and no revocation, so process exit is the only real revocation
// there is, and an identity that dies with the process is what makes that
// true.
//
// No network access happens here: a hostname region is resolved by the DERP
// client at connect time, not by a map fetch.
func NewIdentity(relayHosts []string) (*Identity, error) {
	pk := tailcat.NewPrivateKey()
	reg, err := regionOf(relayHosts)
	if err != nil {
		return nil, err
	}
	pk.Public.Region = []*tailcfg.DERPRegion{reg}
	// Expand normalizes the region and node IDs, which Server.Start requires.
	// With an explicit region present it does no network access.
	if err := pk.Public.Expand(context.Background()); err != nil {
		return nil, fmt.Errorf("transport: normalizing region: %w", err)
	}
	return &Identity{pk: pk}, nil
}

func regionOf(relayHosts []string) (*tailcfg.DERPRegion, error) {
	reg := &tailcfg.DERPRegion{}
	for _, h := range relayHosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if !strings.Contains(h, ".") {
			// A bare word would be taken as a region-name substring to look up
			// in Tailscale's DERP map, which is exactly the network call this
			// whole path exists to avoid. Fail rather than silently phone home.
			return nil, fmt.Errorf("transport: relay %q is not a hostname; "+
				"catdrop requires a self-hosted relay", h)
		}
		reg.Nodes = append(reg.Nodes, &tailcfg.DERPNode{HostName: h})
	}
	if len(reg.Nodes) == 0 {
		return nil, errors.New("transport: at least one relay hostname is required")
	}
	return reg, nil
}

// LoadIdentity reads an identity from a tailcat keyfile, as written by
// "tailcat genkey --region=<relay-hostname>".
//
// Saved identities are a hazard worth stating: the address they produce is
// stable, so anyone holding a token from a previous session can reach a new
// one. Callers should gate this behind an explicit flag.
func LoadIdentity(path string) (*Identity, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("transport: reading identity: %w", err)
	}
	pk := &tailcat.PrivateKey{}
	if err := json.Unmarshal(b, pk); err != nil {
		return nil, fmt.Errorf("transport: parsing identity %s: %w", path, err)
	}
	if pk.Private.IsZero() {
		return nil, fmt.Errorf("transport: identity %s has no private key", path)
	}
	if len(pk.Public.Region) == 0 {
		return nil, fmt.Errorf("transport: identity %s has no pinned relay region; "+
			"regenerate it with 'tailcat genkey --region=<relay-hostname>'", path)
	}
	if err := pk.Public.Expand(context.Background()); err != nil {
		return nil, fmt.Errorf("transport: normalizing region: %w", err)
	}
	return &Identity{pk: pk}, nil
}

// PeerKey returns the identity's public half.
func (id *Identity) PeerKey() PeerKey { return peerKeyOf(id.pk.Private.Public()) }

// RelayHosts returns the relay hostnames the identity is pinned to, for
// startup logging and for the operator to check against their own relay.
func (id *Identity) RelayHosts() []string {
	var out []string
	for _, r := range id.pk.Public.Region {
		for _, n := range r.Nodes {
			out = append(out, n.HostName)
		}
	}
	return out
}

// ListenOptions configures Listen.
type ListenOptions struct {
	// Identity is the server's node identity and pinned relay. Required.
	Identity *Identity

	// Port is the single TCP port served inside the tunnel. Required.
	Port uint16

	// AllowedClients, if non-empty, restricts the server to these peers from
	// the very first handshake. This is the strong path: enforcement is at
	// the handshake, before any WireGuard peer is configured, and a
	// disallowed client gets no reply at all -- not a rejection, not a RST,
	// silence -- so it cannot even confirm a server exists.
	//
	// Leave it empty for a fresh invitation and call AllowOnly on first
	// contact instead.
	AllowedClients []PeerKey

	// Verbose enables tailcat's own logging.
	//
	// Off by default, and that default matters: the tailscale client stack
	// logs every peer's node key and endpoint addresses, which is precisely
	// the metadata catdrop exists not to accumulate.
	Verbose bool

	// Logf, if non-nil, receives catdrop's own transport-level messages. It is
	// separate from Verbose, which controls tailcat's much chattier output.
	Logf func(format string, args ...any)
}

type tcListener struct {
	srv      *tailcat.Server
	token    Token
	port     uint16
	logf     func(string, ...any)
	accepted chan *tcConn

	closeOnce sync.Once
	closed    chan struct{}

	mu     sync.Mutex
	locked bool
	// live tracks accepted connections that have not closed yet, so Drain
	// can close them and let their FINs be transmitted before the engine
	// goes away.
	live map[*tcConn]struct{}
}

// Listen starts a server and returns it once it is ready to hand out a token.
func Listen(opts ListenOptions) (Listener, error) {
	if opts.Identity == nil {
		return nil, errors.New("transport: ListenOptions.Identity is required")
	}
	if opts.Port == 0 {
		return nil, errors.New("transport: ListenOptions.Port is required")
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	tclogf := logger.Discard
	if opts.Verbose {
		tclogf = logger.Logf(logf)
	}

	var allowed []key.NodePublic
	for _, pk := range opts.AllowedClients {
		k, err := nodeKeyOf(pk)
		if err != nil {
			return nil, fmt.Errorf("transport: AllowedClients: %w", err)
		}
		allowed = append(allowed, k)
	}
	reg := opts.Identity.pk.Public.Region[0]
	if p := noteStarted(); p != nil {
		var err error
		if reg, err = viaRegion(p, reg, true); err != nil {
			return nil, err
		}
		p.announce(reg.Nodes[0].HostName)
	}

	l := &tcListener{
		port: opts.Port,
		logf: logf,
		// Unbuffered: a connection is handed over only when a consumer is
		// actually ready for it, so Accept's caller sets the pace.
		accepted: make(chan *tcConn),
		closed:   make(chan struct{}),
		locked:   len(allowed) > 0,
		live:     map[*tcConn]struct{}{},
	}

	priv := opts.Identity.pk.Private
	l.srv = &tailcat.Server{
		Key:    priv,
		Logf:   tclogf,
		Region: reg,

		// Tightens the packet filter to just this one port. Anything else
		// from the tunnel is dropped before netstack and gets no RST, so a
		// client probing another port times out rather than learning it is
		// closed.
		ServedTCPPorts: []filter.PortRange{{First: opts.Port, Last: opts.Port}},

		AllowedClients: allowed,

		// OnTCPForward stays nil. Setting it would widen the packet filter to
		// accept traffic to any destination -- that is exit-node mode, and it
		// is not what catdrop is.

		OnTCP: l.onTCP,
	}
	if err := l.srv.Start(); err != nil {
		return nil, fmt.Errorf("transport: starting server: %w", err)
	}

	// Fail loudly if tailcat's address derivation has moved out from under
	// the copy in addr.go. This runs before a token is ever returned, because
	// everything the allowlist lock does downstream depends on it.
	if err := assertAddrDerivation(priv.Public(), l.srv.Addr()); err != nil {
		l.srv.Close()
		return nil, err
	}

	l.token = Token(l.srv.ConnBlob())
	return l, nil
}

// onTCP is tailcat's per-port gate. It runs on the connection's own
// goroutine and parks there for the connection's lifetime, which is what
// keeps the conn open for whoever received it from Accept.
func (l *tcListener) onTCP(port uint16) func(net.Conn) {
	if port != l.port {
		// Unreachable while ServedTCPPorts is set (the filter drops these
		// first), but returning nil is the correct belt-and-braces answer.
		return nil
	}
	return func(c net.Conn) {
		tc := &tcConn{Conn: c, done: make(chan struct{}), lis: l}
		if ap, err := addrPortOf(c.RemoteAddr()); err == nil {
			tc.peer = peerIDOf(ap.Addr())
		}
		select {
		case l.accepted <- tc:
			l.track(tc)
			// Park until the consumer is finished. Returning early would end
			// the handler while the conn is still in use.
			<-tc.done
			l.untrack(tc)
		case <-l.closed:
			c.Close()
		}
	}
}

func (l *tcListener) Token() Token { return l.token }

func (l *tcListener) Accept(ctx context.Context) (Conn, error) {
	select {
	case c := <-l.accepted:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *tcListener) AllowOnly(pk PeerKey) error {
	k, err := nodeKeyOf(pk)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locked {
		// Already restricted. Adding another key would widen the allowlist,
		// never narrow it, because there is no RemoveAllowedClient.
		return errors.New("transport: server is already locked to a peer")
	}
	l.srv.AddAllowedClient(k)
	l.locked = true
	l.logf("locked to peer %s; further handshakes from anyone else are dropped silently", peerIDForKey(k))
	return nil
}

func (l *tcListener) track(c *tcConn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.live[c] = struct{}{}
}

func (l *tcListener) untrack(c *tcConn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.live, c)
}

// Drain closes every live connection and then waits for the peers to
// acknowledge, bounded by ctx.
//
// Closing first is the part that matters, and it is easy to get wrong. A peer
// blocked reading learns nothing from a server that merely stops responding:
// it waits for an EOF that never arrives. The FIN that produces that EOF is
// only queued when the connection is closed, and it is only transmitted while
// the netstack is still alive -- so it has to happen here, before Close tears
// the engine down.
//
// Expect ctx to expire rather than the wait to complete. Closing first makes
// this side the active closer, so its connections park in TIME-WAIT, and
// tailcat's DrainTCP waits for that timer. The bound is what turns that into
// a short pause instead of a hang; the recipient's clean EOF has already been
// sent by then.
func (l *tcListener) Drain(ctx context.Context) error {
	l.mu.Lock()
	live := make([]*tcConn, 0, len(l.live))
	for c := range l.live {
		live = append(live, c)
	}
	l.mu.Unlock()

	for _, c := range live {
		c.Close()
	}
	return l.srv.DrainTCP(ctx)
}

func (l *tcListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return l.srv.Close()
}

// tcConn is one accepted connection.
type tcConn struct {
	net.Conn
	peer      PeerID
	done      chan struct{}
	lis       *tcListener
	closeOnce sync.Once
}

func (c *tcConn) PeerID() PeerID { return c.peer }

// VerifyPeerKey checks a peer's self-reported identity against the source
// address the transport actually delivered it from.
//
// The binding is what makes the claim trustworthy. tailcat grants each client
// exactly the prefix of its own derived address, so WireGuard's allowed-IPs
// check refuses packets sent from any other peer's address. A claim that
// recomputes to this connection's source address therefore came from a peer
// holding the matching private key.
//
// The check covers the 80 bits the address carries, not all 256. Forging a
// match against someone else's key means finding a second key sharing their
// 80-bit prefix, which is 2^80 work. A peer could instead generate two keys of
// its own that collide (2^40 by the birthday bound) and claim the other one,
// but both are keys it controls, so it gains nothing it did not already have.
func (c *tcConn) VerifyPeerKey(pk PeerKey) bool {
	if c.peer == "" || pk == "" {
		return false
	}
	k, err := nodeKeyOf(pk)
	if err != nil {
		return false
	}
	return peerIDForKey(k) == c.peer
}

func (c *tcConn) Close() error {
	err := c.Conn.Close()
	// Release the parked tailcat handler goroutine exactly once.
	c.closeOnce.Do(func() { close(c.done) })
	return err
}

// NewIdentityFromRegionJSON returns an ephemeral identity pinned to a relay
// region given as JSON (a tailcfg.DERPRegion object).
//
// This is the multi-relay path: rather than a single
// hostname, an operator running several relays serves the region description
// and both sides pin the same one. Note tailcat issue #7 -- client behaviour
// when a DERP map changes over time is not yet robust -- before depending on
// failover between the nodes listed here.
//
// It is also how tests pin a locally-run relay without a hostname.
func NewIdentityFromRegionJSON(b []byte) (*Identity, error) {
	reg := &tailcfg.DERPRegion{}
	if err := json.Unmarshal(b, reg); err != nil {
		return nil, fmt.Errorf("transport: parsing relay region: %w", err)
	}
	if len(reg.Nodes) == 0 {
		return nil, errors.New("transport: relay region lists no nodes")
	}
	pk := tailcat.NewPrivateKey()
	pk.Public.Region = []*tailcfg.DERPRegion{reg}
	if err := pk.Public.Expand(context.Background()); err != nil {
		return nil, fmt.Errorf("transport: normalizing region: %w", err)
	}
	return &Identity{pk: pk}, nil
}
