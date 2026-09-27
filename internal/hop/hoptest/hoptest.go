//go:build !js

// Package hoptest runs hops in-process for tests.
//
// Each hop resolves names from its own table, which holds only the next
// machine, the way a real hop resolves the next name with its own resolver.
// A name that only one hop can resolve therefore proves nobody earlier in the
// chain resolved it. Each hop also keeps its log, which is what the tests
// check: every connection's two neighbours.
package hoptest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/hop"
)

// CA is a throwaway certificate authority for hops' certificates.
type CA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	der  []byte
}

// NewCA returns a fresh CA.
func NewCA(t testing.TB) *CA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hoptest CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &CA{cert: cert, key: key, der: der}
}

// Pool returns a pool holding just the CA, for Chain.RootCAs.
func (ca *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.cert)
	return p
}

// PEM returns the CA's certificate, PEM encoded.
func (ca *CA) PEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.der})
}

// PoolFromPEM parses what PEM returned, in another process.
func PoolFromPEM(b []byte) (*x509.CertPool, error) {
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("hoptest: no certificate in %q", b)
	}
	return p, nil
}

// Leaf returns a certificate for name, issued by the CA.
func (ca *CA) Leaf(t testing.TB, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// Hop is a hop running in this process.
type Hop struct {
	// Name is the hop's hostname, which only whoever reaches it resolves.
	Name string
	// Target is Name with the port the hop listens on, as a chain lists it.
	Target string
	// Addr is the address the hop listens on.
	Addr string

	mu     sync.Mutex
	events []hop.Event
}

// Start runs a hop named name that extends connections to next, a
// host:port, and to nothing else. It resolves next's host to ip, and cannot
// resolve any other name. It stops when the test ends.
func Start(t testing.TB, ca *CA, name, next string, ip netip.Addr) *Hop {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port
	h := &Hop{Name: name, Target: net.JoinHostPort(name, strconv.Itoa(port)), Addr: ln.Addr().String()}
	nextHost, _, err := net.SplitHostPort(next)
	if err != nil {
		t.Fatal(err)
	}
	s := &hop.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{ca.Leaf(t, name)}},
		Allow:     []string{next},
		Dial:      Resolving(map[string]netip.Addr{nextHost: ip}),
		Log:       h.log,
	}
	go s.Serve(ln)
	return h
}

func (h *Hop) log(e hop.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, e)
}

// Events returns the hop's log so far.
func (h *Hop) Events() []hop.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]hop.Event(nil), h.events...)
}

// Locals returns this hop's end of every onward connection it made, which is
// the address the next machine sees it connect from.
func (h *Hop) Locals() map[string]bool {
	out := map[string]bool{}
	for _, e := range h.Events() {
		if e.Local != "" {
			out[e.Local] = true
		}
	}
	return out
}

// CheckNeighbours fails t unless h logged a connection, and every connection
// it logged came from an address in from and went to next, which it reached
// at addr: the hop saw its two neighbours and nothing else.
func (h *Hop) CheckNeighbours(t testing.TB, from map[string]bool, next, addr string) {
	t.Helper()
	evs := h.Events()
	if len(evs) == 0 {
		t.Errorf("%s logged no connection", h.Name)
	}
	for _, e := range evs {
		if e.Err != nil || !from[e.From] || e.Target != next || e.To != addr {
			t.Errorf("%s logged a connection %v; want only connections from %v to %s at %s", h.Name, e, keys(from), next, addr)
		}
	}
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Resolving returns a dial function that resolves names from table alone
// and refuses any other name.
func Resolving(table map[string]netip.Addr) hop.DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ip, ok := table[host]
		if !ok {
			return nil, fmt.Errorf("hoptest: cannot resolve %q here", host)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
}

// Recorder is a dial function that records the local address of every
// connection it opens, which is the address the machine it reached sees.
type Recorder struct {
	// Dial opens the connections; if nil, a net.Dialer does.
	Dial hop.DialFunc

	mu     sync.Mutex
	locals []string
}

// DialContext dials with r.Dial and records the connection.
func (r *Recorder) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dial := r.Dial
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	c, err := dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.locals = append(r.locals, c.LocalAddr().String())
	return c, nil
}

// Locals returns the local address of every connection opened so far.
func (r *Recorder) Locals() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]bool{}
	for _, l := range r.locals {
		out[l] = true
	}
	return out
}
