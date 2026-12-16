//go:build !js

package hop

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Chain reaches addresses through a fixed list of hops.
type Chain struct {
	// Hops lists the hops in order, each as host:port.
	Hops []string

	// Dial reaches the first hop, and is handed its name unresolved. If
	// nil, a net.Dialer is used, which resolves the name locally.
	Dial DialFunc

	// RootCAs verifies the hops' certificates. If nil, the system's roots
	// do, as for any HTTPS server.
	RootCAs *x509.CertPool
}

// DialContext connects to addr through the hops. addr's name is resolved by
// the last hop, never here.
//
// The connection it returns is wrapped in one TLS layer per hop. Whatever is
// sent over it passes each hop encrypted to the next one, so run TLS to addr
// on top of it, as the DERP client does, or the last hop reads it.
func (c *Chain) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" {
		return nil, fmt.Errorf("hop: cannot carry %s", network)
	}
	if len(c.Hops) == 0 {
		return nil, errors.New("hop: no hops to go through")
	}
	dial := c.Dial
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	base, err := dial(ctx, "tcp", c.Hops[0])
	if err != nil {
		return nil, fmt.Errorf("hop: reaching %s: %w", c.Hops[0], err)
	}

	// Every layer reads and writes through base, so its deadline bounds
	// them all, and cancelling ctx interrupts whichever step is running.
	if d, ok := ctx.Deadline(); ok {
		base.SetDeadline(d)
	}
	stop := context.AfterFunc(ctx, func() { base.SetDeadline(time.Unix(1, 0)) })

	conn := base
	for i, h := range c.Hops {
		next := addr
		if i+1 < len(c.Hops) {
			next = c.Hops[i+1]
		}
		if conn, err = c.extend(ctx, conn, h, next); err != nil {
			stop()
			base.Close()
			if ctx.Err() != nil {
				err = ctx.Err()
			} else if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
				// base's deadline is ctx's, and can fire a moment before
				// ctx's own timer marks it done: the cause is the same.
				err = context.DeadlineExceeded
			}
			return nil, fmt.Errorf("hop: %s extending to %s: %w", h, next, err)
		}
	}
	if !stop() {
		// ctx ended, and may have cut the connection off already.
		base.Close()
		return nil, ctx.Err()
	}
	base.SetDeadline(time.Time{})
	return conn, nil
}

// extend opens TLS to hop over under and asks it to extend to next. It
// returns the stream to next, still inside that TLS layer.
func (c *Chain) extend(ctx context.Context, under net.Conn, hop, next string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(hop)
	if err != nil {
		return nil, err
	}
	tc := tls.Client(under, &tls.Config{
		ServerName: host,
		RootCAs:    c.RootCAs,
		MinVersion: tls.VersionTLS13,
	})
	if err := tc.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(tc, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", next, next); err != nil {
		return nil, err
	}
	br := bufio.NewReader(tc)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("refused: %s", resp.Status)
	}
	if br.Buffered() > 0 {
		// Nothing should follow the reply until the next layer's TLS
		// handshake, which this side starts, but keep it if it does.
		return &bufferedConn{Conn: tc, r: br}, nil
	}
	return tc, nil
}

// bufferedConn is a connection some of whose input was already read into r.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) { return b.r.Read(p) }
