//go:build !js

package engine

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/via"
)

// Network says how a transfer reaches its relay and its broker. The zero
// value is the fast default: whatever relay the caller is configured with,
// reached directly, with a direct path to the peer when one can be made.
type Network struct {
	// Relay is the hostnames of a relay to rendezvous at, alternates within
	// one region. A sender needs a relay; a recipient learns it from the
	// invitation and ignores this.
	Relay []string

	// RelayRegion is a DERP region as JSON, or @path to a file holding one,
	// instead of Relay.
	RelayRegion string

	// Broker is the base URL short links are stored at. "none" means hand
	// out the whole invitation even when a broker is known.
	Broker string

	// Registries are references to signed lists of public nodes. They supply
	// a relay and a broker when none is given, and hops for Private.
	Registries []string

	// Node names the public node to use as relay and broker. Empty means
	// choose one.
	Node string

	// Private sends everything through the relay, so the peer is never told
	// this machine's addresses, and reaches the relay through two hops with
	// different operators when the registries offer them, so the relay is
	// not told either.
	Private bool

	// RelayOnly is the first half of Private alone: the peer is not told
	// this machine's addresses, and the relay still sees them.
	RelayOnly bool

	// Hops is a hop chain to use, in order, instead of one chosen from the
	// registries. It implies RelayOnly.
	Hops []string

	// Via is a SOCKS5 proxy URL to reach the relay and the broker through,
	// or the first hop when there are hops. It implies RelayOnly.
	Via string

	// CA is a PEM file of certificates to trust besides the system's, for
	// relays, hops and brokers of your own that have no public certificate:
	// a local test node above all.
	CA string
}

// route is the path this process's connections to the relay and the broker
// take: through a proxy, then along hops, or neither.
//
// The hops can be set after the route is in use. A recipient opening a link
// has to reach the broker before it knows which relay the invitation names,
// and which hops are safe depends on who runs that relay.
type route struct {
	relayOnly bool
	proxy     *via.Proxy
	// rootCAs is the system's certificate authorities and the CA file's
	// together, or nil for the system's alone. extraCAs is the CA file's
	// alone.
	rootCAs  *x509.CertPool
	extraCAs *x509.CertPool
	// routed says connections go through dial, whatever it does at the time.
	routed bool

	mu   sync.Mutex
	hops []string
}

// newRoute works out the fixed part of the route from n. auto says the caller
// may add hops later, so connections must go through dial from the start.
func newRoute(n Network, auto bool) (*route, error) {
	r := &route{relayOnly: n.Private || n.RelayOnly}
	if n.Via != "" {
		p, err := via.Parse(n.Via)
		if err != nil {
			return nil, err
		}
		r.proxy = p
	}
	if len(n.Hops) > 0 {
		hops, err := hop.ParseList(strings.Join(n.Hops, ","))
		if err != nil {
			return nil, fmt.Errorf("hops: %w", err)
		}
		r.hops = hops
	}
	if n.CA != "" {
		b, err := os.ReadFile(n.CA)
		if err != nil {
			return nil, fmt.Errorf("CA file: %w", err)
		}
		r.extraCAs = x509.NewCertPool()
		if !r.extraCAs.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("CA file: %s holds no certificates", n.CA)
		}
		if r.rootCAs, err = x509.SystemCertPool(); err != nil {
			r.rootCAs = x509.NewCertPool()
		}
		r.rootCAs.AppendCertsFromPEM(b)
	}
	if r.proxy != nil || len(r.hops) > 0 {
		// Without relay-only the peer is told this machine's addresses, so
		// hiding them from the relay alone would achieve little.
		r.relayOnly = true
	}
	r.routed = r.proxy != nil || len(r.hops) > 0 || auto
	return r, nil
}

func (r *route) currentHops() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.hops...)
}

func (r *route) setHops(hops []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hops = append([]string(nil), hops...)
}

// dial connects to addr along the route as it stands now.
func (r *route) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var base transport.DialFunc
	if r.proxy != nil {
		base = r.proxy.DialContext
	}
	if hops := r.currentHops(); len(hops) > 0 {
		c := &hop.Chain{Hops: hops, Dial: base, RootCAs: r.rootCAs}
		return c.DialContext(ctx, network, addr)
	}
	if base != nil {
		return base(ctx, network, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// httpClient returns the client for requests that must follow the route, the
// broker's above all, or nil for the default client when the route is direct
// and the system's certificate authorities will do.
func (r *route) httpClient() *http.Client {
	if !r.routed && r.rootCAs == nil {
		return nil
	}
	c := via.HTTPClient(r.dial)
	if r.rootCAs != nil {
		c.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: r.rootCAs, MinVersion: tls.VersionTLS12}
	}
	return c
}

// pinTimeout bounds the look at a relay's certificate that pin takes.
const pinTimeout = 10 * time.Second

// pin returns the pin for the relay at host:port if its certificate is one
// the CA file vouches for, and "" if there is no CA file or the relay's
// certificate is not from it: an ordinary relay, checked the ordinary way.
//
// The tunnel library checks a relay against the system's authorities or
// against one pinned certificate, and takes no others. So a relay that only
// the CA file vouches for is verified here, against that file, and the
// certificate it showed is then the only one the tunnel will accept from it.
// The connection follows the route, like every other to the relay.
func (r *route) pin(ctx context.Context, host string, port int) string {
	if r.extraCAs == nil {
		return ""
	}
	if port == 0 {
		port = 443
	}
	ctx, cancel := context.WithTimeout(ctx, pinTimeout)
	defer cancel()
	raw, err := r.dial(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return ""
	}
	defer raw.Close()
	if d, ok := ctx.Deadline(); ok {
		raw.SetDeadline(d)
	}
	c := tls.Client(raw, &tls.Config{ServerName: host, RootCAs: r.extraCAs, MinVersion: tls.VersionTLS12})
	if err := c.HandshakeContext(ctx); err != nil {
		return ""
	}
	certs := c.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return ""
	}
	sum := sha256.Sum256(certs[0].Raw)
	return hex.EncodeToString(sum[:])
}

// enable applies the route to every tunnel this process starts. It must run
// before the first tunnel, and cannot be undone.
func (r *route) enable() error {
	if !r.relayOnly {
		return nil
	}
	if err := transport.EnableRelayOnly(); err != nil {
		return err
	}
	if !r.routed {
		return nil
	}
	return transport.EnableVia(r.dial)
}

// describe says, for the person running it, what the route hides and from
// whom. peer is what the other side is called: "recipient" or "sender".
func (r *route) describe(peer string) (msg string, warn string) {
	hops := r.currentHops()
	switch {
	case !r.relayOnly:
		return "", ""
	case r.proxy == nil && len(hops) == 0:
		return fmt.Sprintf("relay-only: the %s is not told this machine's addresses; the relay still sees its IP", peer), ""
	case len(hops) == 0:
		return fmt.Sprintf("relay-only via %s: the %s is not told this machine's addresses, "+
			"and the relay and the broker see the proxy's", r.proxy, peer), ""
	case r.proxy == nil:
		msg = fmt.Sprintf("relay-only through %s: the %s is not told this machine's addresses, "+
			"the relay and the broker see the last hop's, and only the first hop sees this machine's",
			strings.Join(hops, ", "), peer)
	default:
		msg = fmt.Sprintf("relay-only via %s, then through %s: the %s is not told this machine's addresses, "+
			"the relay and the broker see the last hop's, and the first hop sees the proxy's",
			r.proxy, strings.Join(hops, ", "), peer)
	}
	if len(hops) == 1 {
		warn = "a single hop sees both where this connection comes from and which relay it reaches; use two"
	}
	return msg, warn
}

// identityFor builds a sender's identity from an explicit relay setting.
func identityFor(n Network) (*transport.Identity, error) {
	switch {
	case n.RelayRegion != "" && len(n.Relay) > 0:
		return nil, errors.New("a relay and a relay region are alternatives; give one")
	case n.RelayRegion != "":
		b := []byte(n.RelayRegion)
		if path, ok := strings.CutPrefix(n.RelayRegion, "@"); ok {
			var err error
			if b, err = os.ReadFile(path); err != nil {
				return nil, fmt.Errorf("relay region: %w", err)
			}
		}
		return transport.NewIdentityFromRegionJSON(b)
	default:
		return transport.NewIdentity(n.Relay)
	}
}
