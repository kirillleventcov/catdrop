// Package via routes catdrop's own outbound connections, to the relay and to
// the broker, through a SOCKS5 proxy such as Tor, so that neither of them sees
// this machine's IP address.
//
// Hostnames always reach the proxy unresolved. Resolving them here would tell
// the local resolver, and whoever can watch it, which relay and broker are in
// use; the proxy's exit resolves them instead.
package via

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/proxy"
)

// Proxy is an upstream SOCKS5 proxy.
type Proxy struct {
	u *url.URL
	d proxy.ContextDialer
}

// Parse parses a proxy URL: socks5://host:port, optionally with
// user:password@ (which Tor uses to keep circuits apart).
//
// socks5h:// is accepted as a synonym. Unlike curl, which resolves names
// locally for socks5://, both schemes always hand the name to the proxy.
func Parse(s string) (*Proxy, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("via: %w", err)
	}
	if u.Scheme != "socks5" && u.Scheme != "socks5h" {
		return nil, fmt.Errorf("via: %s: only socks5:// proxies are supported, e.g. socks5://127.0.0.1:9050 for Tor", u.Redacted())
	}
	if u.Hostname() == "" || u.Port() == "" {
		return nil, fmt.Errorf("via: %s: the proxy needs a host and a port, e.g. socks5://127.0.0.1:9050", u.Redacted())
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("via: %s: a proxy URL has no path, query or fragment", u.Redacted())
	}
	var auth *proxy.Auth
	if u.User != nil {
		pass, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: pass}
	}
	d, err := proxy.SOCKS5("tcp", u.Host, auth, &net.Dialer{Timeout: 30 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("via: %w", err)
	}
	cd, ok := d.(proxy.ContextDialer)
	if !ok {
		return nil, errors.New("via: the SOCKS5 dialer does not take a context")
	}
	return &Proxy{u: u, d: cd}, nil
}

// String returns the proxy URL with any password redacted.
func (p *Proxy) String() string { return p.u.Redacted() }

// DialContext connects to addr through the proxy. A hostname in addr goes to
// the proxy as a name and is resolved there, never here.
func (p *Proxy) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.d.DialContext(ctx, network, addr)
}

// HTTPClient returns an HTTP client that makes every connection through the
// proxy, for talking to the broker.
func (p *Proxy) HTTPClient() *http.Client { return HTTPClient(p.DialContext) }

// HTTPClient returns an HTTP client that makes every connection with dial,
// for talking to the broker along the same route as to the relay: through a
// proxy, a chain of hops, or both.
//
// It deliberately ignores HTTP_PROXY and the like. A request that went
// anywhere but through dial would reach the broker from this machine's own
// address. The timeout is longer than the broker client's default because a
// proxy like Tor can take seconds to open a circuit.
func HTTPClient(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Client {
	return &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dial,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 30 * time.Second,
			IdleConnTimeout:     90 * time.Second,
		},
	}
}
