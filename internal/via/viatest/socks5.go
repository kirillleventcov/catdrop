// Package viatest provides a SOCKS5 proxy for tests, standing in for Tor.
package viatest

import (
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
)

// SOCKS5 is a minimal SOCKS5 proxy: no authentication, CONNECT only.
//
// It resolves names from its own table, like a Tor exit resolving them at the
// far end, so a name only it knows proves the client never resolved that
// name itself. It records the local address of every connection it opens,
// which is the address its destinations see.
type SOCKS5 struct {
	ln    net.Listener
	hosts map[string]netip.Addr

	mu       sync.Mutex
	resolved []string
	outbound map[string]bool
}

// NewSOCKS5 starts a proxy that resolves the names in hosts. It is closed
// when the test ends.
func NewSOCKS5(t testing.TB, hosts map[string]netip.Addr) *SOCKS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &SOCKS5{ln: ln, hosts: hosts, outbound: map[string]bool{}}
	t.Cleanup(func() { ln.Close() })
	go s.serve()
	return s
}

// URL returns the proxy's socks5:// URL.
func (s *SOCKS5) URL() string { return "socks5://" + s.ln.Addr().String() }

// Resolved returns every name the proxy was asked to connect to, in order.
func (s *SOCKS5) Resolved() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.resolved...)
}

// Made reports whether addr is the local address of a connection the proxy
// opened.
func (s *SOCKS5) Made(addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outbound[addr]
}

func (s *SOCKS5) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(c)
	}
}

// Reply codes from RFC 1928.
const (
	repSucceeded       = 0x00
	repHostUnreachable = 0x04
	repCmdUnsupported  = 0x07
	repAddrUnsupported = 0x08
)

func (s *SOCKS5) handle(c net.Conn) {
	defer c.Close()
	// Greeting: version, method count, methods. Always pick "no auth".
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[0] != 5 {
		return
	}
	if _, err := io.ReadFull(c, make([]byte, hdr[1])); err != nil {
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}

	// Request: version, command, reserved, address type, address, port.
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return
	}
	var ip netip.Addr
	switch req[3] {
	case 1, 4: // IPv4, IPv6
		b := make([]byte, 4)
		if req[3] == 4 {
			b = make([]byte, 16)
		}
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		ip, _ = netip.AddrFromSlice(b)
	case 3: // a name, resolved here
		var n [1]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return
		}
		name := make([]byte, n[0])
		if _, err := io.ReadFull(c, name); err != nil {
			return
		}
		s.mu.Lock()
		s.resolved = append(s.resolved, string(name))
		s.mu.Unlock()
		var ok bool
		if ip, ok = s.hosts[string(name)]; !ok {
			reply(c, repHostUnreachable)
			return
		}
	default:
		reply(c, repAddrUnsupported)
		return
	}
	var port [2]byte
	if _, err := io.ReadFull(c, port[:]); err != nil {
		return
	}
	if req[1] != 1 { // CONNECT
		reply(c, repCmdUnsupported)
		return
	}

	target := net.JoinHostPort(ip.String(), strconv.Itoa(int(binary.BigEndian.Uint16(port[:]))))
	up, err := net.Dial("tcp", target)
	if err != nil {
		reply(c, repHostUnreachable)
		return
	}
	defer up.Close()
	s.mu.Lock()
	s.outbound[up.LocalAddr().String()] = true
	s.mu.Unlock()
	if reply(c, repSucceeded) != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(up, c); done <- struct{}{} }()
	go func() { io.Copy(c, up); done <- struct{}{} }()
	<-done
}

// reply sends a SOCKS5 reply with an empty bound address.
func reply(c net.Conn, code byte) error {
	_, err := c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}
