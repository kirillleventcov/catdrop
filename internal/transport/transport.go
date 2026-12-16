// Package transport is the seam between catdrop and tailcat.
//
// It is the ONLY package in this module that imports tailcat. tailcat's
// README states plainly that its Go API, CLI flags, output format and wire
// format may all change, and singles out the key-derived peer address as an
// implementation detail that might be removed entirely. Isolating it here
// means a breaking upstream change touches one directory, and it is also the
// seam where a raw wireguard-go implementation would be substituted if
// tailcat were abandoned.
//
// Nothing here knows about frames, manifests or files; nothing outside here
// knows about node keys, DERP or netstack.
package transport

import (
	"context"
	"errors"
	"net"
)

// Token is a bearer capability to reach one server.
//
// It encodes the server's public key plus relay routing info. Anyone holding
// it can attempt a connection: there is no expiry field, no revocation and no
// rotation. The only lifecycle controls are an ephemeral key (the token dies
// with the process) and the allowlist (see Listener.AllowOnly).
type Token string

// PeerID identifies a peer within one server session. It is derived from, but
// is not, the peer's full transport identity: tailcat's address holds only the
// first 80 bits of the node key.
//
// It is unforgeable, because WireGuard's allowed-IPs check binds the source
// address to the peer key, so no peer can send from another peer's address.
// It is empty if the transport cannot supply it.
type PeerID string

// PeerKey is a peer's full transport identity, in a stable text form that is
// safe to persist and to compare byte for byte. It is opaque outside this
// package.
type PeerKey string

// Raw returns the wire encoding of pk, for carrying in a HELLO frame.
func (pk PeerKey) Raw() ([]byte, error) { return rawOfPeerKey(pk) }

// PeerKeyFromRaw parses the wire encoding produced by PeerKey.Raw.
func PeerKeyFromRaw(b []byte) (PeerKey, error) { return peerKeyFromRaw(b) }

// ErrNoPeerKey is returned by AllowOnly when a peer's full identity is not
// available, so the transport-level lock cannot be engaged. Callers must fall
// back to pinning the PeerID and rejecting HELLO from any other one, and must
// say so loudly: that fallback still authenticates the data plane, but it
// leaves unauthorised peers able to complete the handshake and grow the
// server's peer map without bound.
var ErrNoPeerKey = errors.New("transport: peer's full key is unavailable")

// Listener is a server accepting connections over the tunnel.
type Listener interface {
	// Token returns the bearer capability clients need to connect.
	Token() Token

	// Accept returns the next connection, or ctx's error.
	Accept(ctx context.Context) (Conn, error)

	// AllowOnly restricts the server to exactly the peers pks for all
	// SUBSEQUENT handshakes. It needs at least one key, and checks every key
	// before adding any, so an error leaves the server as it was.
	//
	// Two properties matter to callers:
	//
	// It gates new handshakes only. A peer that has already handshaked keeps
	// its established session, because the underlying peer map is never
	// pruned. In practice nobody outside pks has handshaked at the point this
	// is called, but a token leaked before the recipients connected changes
	// that.
	//
	// It is one-way. A second call is an error, and there is no way to reopen
	// the server: tailcat has no RemoveAllowedClient. So the whole set has to
	// be known before calling, which is why a session waits until its last
	// recipient has arrived. A mis-pinned session is recovered by restarting
	// the server, which is cheap because the key is ephemeral and the token
	// dies with the process anyway.
	AllowOnly(pks ...PeerKey) error

	// Drain blocks until every connection has been acknowledged closed by the
	// peer, or ctx expires.
	//
	// Every exit path must call it. The whole TCP stack runs in this process,
	// so exiting right after closing a connection can discard the FIN before
	// it is ever transmitted, leaving the recipient waiting for an EOF that
	// never arrives.
	Drain(ctx context.Context) error

	// Close shuts the server down. The token stops working.
	Close() error
}

// Conn is one accepted connection.
type Conn interface {
	net.Conn

	// PeerID returns the connection's peer identifier, or "" if unavailable.
	PeerID() PeerID

	// VerifyPeerKey reports whether pk is the full identity behind PeerID().
	//
	// This is what makes a peer's self-reported identity in HELLO safe to
	// act on: the claim is checked against the connection's source address,
	// which WireGuard's allowed-IPs check has already bound to the peer's
	// actual key.
	VerifyPeerKey(pk PeerKey) bool
}

// Client is one outbound connection to a server.
//
// It is deliberately single-stream. Each Client runs its own handshake under
// its own identity, and two Clients sharing an identity would collide on the
// server's peer map, which is keyed by node key. Concurrent streams mean
// concurrent Clients with distinct identities; catdrop instead multiplexes
// inside the framing and keeps one stream.
type Client interface {
	// PeerKey returns this client's own full identity, for HELLO.
	PeerKey() PeerKey

	// Dial opens the single TCP stream to port on the server.
	Dial(ctx context.Context, port uint16) (net.Conn, error)

	// Close shuts the client down.
	Close() error
}

// Dialer opens client connections.
type Dialer interface {
	Dial(ctx context.Context, t Token, port uint16) (net.Conn, error)
}

// DialFunc opens a connection to addr, the way net.Dialer.DialContext does.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)
