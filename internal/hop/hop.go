//go:build !js

// Package hop is how catdrop reaches its relay through a chain of cathop
// forwarders, so that no single machine sees both where a connection comes
// from and where it goes.
//
// A client opens TLS to the first hop and asks it, with an HTTP CONNECT, to
// extend to the second. Inside that it opens TLS to the second hop and asks
// it to extend to the relay. What comes back is a byte stream to the relay,
// wrapped in one TLS layer per hop, and the DERP client adds its own TLS to
// the relay on top. Each hop decrypts only its own layer, which holds the
// name of the next machine and nothing else it can read: it learns the
// machine before it and the one after it.
//
// Names are resolved where they are used. The client resolves only the first
// hop, or hands it to a proxy unresolved; each hop resolves the next.
//
// A hop forwards only to the host:port pairs its operator lists, so it is
// never an open proxy.
package hop

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// DefaultPort is the port a hop is reached on when none is given.
const DefaultPort = 443

// ParseList parses a comma-separated list of hosts, each with an optional
// :port, into host:port pairs. It serves both a client's --hops and a hop's
// --allow.
func ParseList(s string) ([]string, error) {
	var out []string
	for _, e := range strings.Split(s, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		hp, err := parseHostPort(e)
		if err != nil {
			return nil, err
		}
		out = append(out, hp)
	}
	if len(out) == 0 {
		return nil, errors.New("hop: the list is empty")
	}
	return out, nil
}

// parseHostPort normalizes host[:port] to host:port, adding DefaultPort.
func parseHostPort(s string) (string, error) {
	if strings.ContainsAny(s, "/@?#") {
		return "", fmt.Errorf("hop: %q is not a host or host:port", s)
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		// No port, or a bare IPv6 address.
		host, port = strings.Trim(s, "[]"), strconv.Itoa(DefaultPort)
	}
	host = normHost(host)
	if host == "" {
		return "", fmt.Errorf("hop: %q has no host", s)
	}
	if _, err := netip.ParseAddr(host); err != nil && strings.Contains(host, ":") {
		return "", fmt.Errorf("hop: %q is not a host or host:port", s)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", fmt.Errorf("hop: %q has a bad port", s)
	}
	return net.JoinHostPort(host, port), nil
}

func normHost(h string) string { return strings.ToLower(strings.TrimSuffix(h, ".")) }

// DialFunc opens a connection to addr, the way net.Dialer.DialContext does.
type DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)
