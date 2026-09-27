package e2e

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/transport"
	"go4.org/mem"
	"tailscale.com/derp"
	"tailscale.com/disco"
	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

// relayTap sits between the tunnel endpoints and the DERP relay and reads
// every frame the relay delivers, so a test can check what each peer was
// actually sent rather than what the configuration says it should be.
//
// It terminates the endpoints' TLS itself, which works because the test
// relay's node is marked InsecureForTests, and opens its own TLS connection
// to the real relay for each one. It also records where each connection
// came from, which is the address the relay would see.
//
// Disco messages, the only relayed packets that carry addresses, are sealed
// between the two peers' disco keys. tailcat reuses each node key as its disco
// key, so the tap opens them with the client's private key. The meow ping,
// which announces the client's disco key in the clear, is how it checks that
// assumption still holds, and anything it cannot open or classify is
// reported rather than skipped.
type relayTap struct {
	ln     net.Listener
	target string // the real relay, host:port

	mu     sync.Mutex
	client key.NodePublic   // the client whose disco key the tap holds
	disco  key.DiscoPrivate // that client's disco key
	sealed []sealedDisco    // disco messages delivered, opened in report
	rep    tapReport
}

// sealedDisco is one relayed disco message, kept until report opens it.
type sealedDisco struct {
	to  key.NodePublic // who the relay delivered it to
	pkt []byte
}

// tapReport is what the relay delivered to the peers.
type tapReport struct {
	// Addrs lists every real address a peer was sent, one entry each.
	Addrs []string
	// Opened counts disco messages the tap read; Unread those it could not.
	Opened, Unread int
	// Odd lists packets and frames the tap could not classify. Any of them
	// could carry an address the tap did not see.
	Odd []string
	// MeowMatch is set once a meow ping announced the disco key the tap
	// opens messages with. Without it, the tap cannot vouch for anything.
	MeowMatch bool
	// ToClient and ToServer count relayed WireGuard transport-data bytes.
	ToClient, ToServer int64
	// Sources lists the address of every connection that reached the relay,
	// DERP or otherwise, in the order they arrived.
	Sources []string
}

// tappedRelay starts a local DERP relay behind a tap and returns the relay
// region, as JSON, that sends both peers through the tap.
//
// If host is not empty, the region names the relay by that hostname alone,
// as a real one is named, instead of by IP address. Whoever connects then has
// to resolve host to 127.0.0.1 themselves.
func tappedRelay(t *testing.T, host string) ([]byte, *relayTap) {
	t.Helper()
	dm := integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1")
	reg := dm.Regions[1]
	if reg == nil || len(reg.Nodes) != 1 {
		t.Fatal("the test DERP map does not have exactly one node in region 1")
	}
	n := reg.Nodes[0]
	if !n.InsecureForTests {
		t.Fatal("the test relay verifies certificates, so the tap cannot sit in front of it")
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", tapTLSConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	tap := &relayTap{
		ln:     ln,
		target: net.JoinHostPort(n.IPv4, strconv.Itoa(n.DERPPort)),
	}
	t.Cleanup(func() { ln.Close() })
	go tap.accept()

	n.DERPPort = ln.Addr().(*net.TCPAddr).Port
	if host != "" {
		n.HostName = host
		n.IPv4, n.IPv6, n.STUNTestIP = "", "", ""
	}
	b, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	return b, tap
}

// tapTLSConfig returns a throwaway self-signed certificate for the tap.
func tapTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
}

// watch gives the tap the client's private key, which it needs to open the
// disco messages between that client and the server.
func (tp *relayTap) watch(t *testing.T, id *transport.ClientIdentity) {
	t.Helper()
	text, err := id.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	var priv key.NodePrivate
	if err := priv.UnmarshalText(text); err != nil {
		t.Fatal(err)
	}
	raw := priv.Raw32()
	tp.mu.Lock()
	defer tp.mu.Unlock()
	tp.client = priv.Public()
	tp.disco = key.DiscoPrivateFromRaw32(mem.B(raw[:]))
}

func (tp *relayTap) accept() {
	for {
		c, err := tp.ln.Accept()
		if err != nil {
			return
		}
		tp.mu.Lock()
		tp.rep.Sources = append(tp.rep.Sources, c.RemoteAddr().String())
		tp.mu.Unlock()
		go tp.serve(c)
	}
}

// serve relays one endpoint's connection to the real relay, reading it on
// the way through.
func (tp *relayTap) serve(c net.Conn) {
	defer c.Close()
	up, err := tls.Dial("tcp", tp.target, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		tp.odd("dialing the real relay: %v", err)
		return
	}
	defer up.Close()

	// The key of the endpoint on this connection, from its ClientInfo
	// frame. Guarded by tp.mu, since each direction runs on its own
	// goroutine.
	owner := new(key.NodePublic)
	done := make(chan struct{}, 2)
	go func() { tp.pipe(up, c, owner, true); done <- struct{}{} }()
	go func() { tp.pipe(c, up, owner, false); done <- struct{}{} }()
	// DERP never half-closes, so one direction ending ends the connection;
	// the deferred closes unblock the other.
	<-done
}

// maxTapFrame bounds a frame the tap will buffer. DERP packets are at most
// 64 KiB, so anything near this is not DERP.
const maxTapFrame = 1 << 20

// pipe copies one direction of a relay connection, inspecting each frame.
func (tp *relayTap) pipe(dst io.Writer, src io.Reader, owner *key.NodePublic, fromEndpoint bool) {
	br := bufio.NewReader(src)
	framed, err := copyHTTPHead(dst, br, fromEndpoint)
	if err != nil {
		return
	}
	if !framed {
		// Not a DERP connection (a netcheck latency probe, say): nothing
		// relayed between peers crosses it.
		io.Copy(dst, br)
		return
	}
	for {
		typ, n, err := derp.ReadFrameHeader(br)
		if err != nil {
			return
		}
		if n > maxTapFrame {
			tp.odd("frame of %d bytes", n)
			return
		}
		frame := make([]byte, derp.FrameHeaderLen+int(n))
		frame[0] = byte(typ)
		binary.BigEndian.PutUint32(frame[1:derp.FrameHeaderLen], n)
		if _, err := io.ReadFull(br, frame[derp.FrameHeaderLen:]); err != nil {
			return
		}
		tp.inspect(owner, typ, frame[derp.FrameHeaderLen:], fromEndpoint)
		if _, err := dst.Write(frame); err != nil {
			return
		}
	}
}

// copyHTTPHead forwards the HTTP request or response that opens a relay
// connection and reports whether DERP frames follow it.
func copyHTTPHead(dst io.Writer, br *bufio.Reader, fromEndpoint bool) (framed bool, err error) {
	if !fromEndpoint {
		// A fast-start relay skips its HTTP response entirely.
		b, err := br.Peek(5)
		if err != nil {
			return false, err
		}
		if string(b) != "HTTP/" {
			return true, nil
		}
	}
	var head bytes.Buffer
	for {
		line, err := br.ReadString('\n')
		head.WriteString(line)
		if err != nil {
			return false, err
		}
		if line == "\r\n" {
			break
		}
	}
	if _, err := dst.Write(head.Bytes()); err != nil {
		return false, err
	}
	h := strings.ToLower(head.String())
	if fromEndpoint {
		return strings.Contains(h, "\r\nupgrade: derp\r\n"), nil
	}
	return strings.HasPrefix(h, "http/1.1 101 "), nil
}

// inspect looks at one frame. Only what the relay delivers matters, since
// that is what a peer receives; what an endpoint sends is read only to learn
// whose connection this is.
func (tp *relayTap) inspect(owner *key.NodePublic, typ derp.FrameType, body []byte, fromEndpoint bool) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	if fromEndpoint {
		if typ == derp.FrameClientInfo && len(body) >= derp.KeyLen {
			*owner = key.NodePublicFromRaw32(mem.B(body[:derp.KeyLen]))
		}
		return
	}
	switch typ {
	case derp.FrameRecvPacket:
		if len(body) < derp.KeyLen {
			tp.oddLocked("short RecvPacket frame")
			return
		}
		tp.inspectPacketLocked(*owner, body[derp.KeyLen:])
	case derp.FramePeerPresent:
		// Sent only to mesh watchers, and it carries another client's
		// IP:port. An endpoint receiving one has been handed an address.
		tp.rep.Addrs = append(tp.rep.Addrs, "a PeerPresent frame, which carries a client's IP:port")
	case derp.FrameServerKey, derp.FrameServerInfo, derp.FrameKeepAlive, derp.FramePeerGone,
		derp.FramePing, derp.FramePong, derp.FrameHealth, derp.FrameRestarting:
	default:
		tp.oddLocked("frame type %#x from the relay", byte(typ))
	}
}

// meowMagic starts tailcat's handshake packets, which are relayed in the
// clear: "meow", a type byte, then for a ping the sender's node and disco
// keys.
const meowMagic = "meow"

func (tp *relayTap) inspectPacketLocked(to key.NodePublic, pkt []byte) {
	switch {
	case bytes.HasPrefix(pkt, []byte(meowMagic)):
		const ping, pingLen = 0x01, len(meowMagic) + 1 + 2*32
		if len(pkt) >= pingLen && pkt[len(meowMagic)] == ping {
			announced := key.DiscoPublicFromRaw32(mem.B(pkt[len(meowMagic)+1+32 : pingLen]))
			if !tp.disco.IsZero() && announced == tp.disco.Public() {
				tp.rep.MeowMatch = true
			}
		}
	case disco.LooksLikeDiscoWrapper(pkt):
		tp.sealed = append(tp.sealed, sealedDisco{to: to, pkt: bytes.Clone(pkt)})
	case isWireGuard(pkt):
		const transportData = 4
		if pkt[0] == transportData {
			if to == tp.client {
				tp.rep.ToClient += int64(len(pkt))
			} else {
				tp.rep.ToServer += int64(len(pkt))
			}
		}
	default:
		tp.oddLocked("unclassified %d-byte packet starting %x", len(pkt), pkt[:min(len(pkt), 8)])
	}
}

// isWireGuard reports whether pkt starts with a WireGuard message header:
// a type from 1 to 4 and three reserved zero bytes.
func isWireGuard(pkt []byte) bool {
	return len(pkt) >= 4 && pkt[0] >= 1 && pkt[0] <= 4 && pkt[1] == 0 && pkt[2] == 0 && pkt[3] == 0
}

func (tp *relayTap) odd(format string, args ...any) {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	tp.oddLocked(format, args...)
}

func (tp *relayTap) oddLocked(format string, args ...any) {
	tp.rep.Odd = append(tp.rep.Odd, fmt.Sprintf(format, args...))
}

// report opens every disco message delivered so far and returns what the
// peers were sent.
func (tp *relayTap) report() tapReport {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	r := tp.rep
	r.Addrs = append([]string(nil), r.Addrs...)
	r.Odd = append([]string(nil), r.Odd...)
	r.Sources = append([]string(nil), r.Sources...)

	ours := tp.disco.Public()
	for _, m := range tp.sealed {
		src, _ := disco.Source(m.pkt)
		sender := key.DiscoPublicFromRaw32(mem.B(src))
		// A message from the server is opened with the key it came from.
		// One from the client needs the server's disco key, which tailcat
		// takes from the server's node key: the key it was delivered to.
		peer := sender
		if sender == ours {
			raw := m.to.Raw32()
			peer = key.DiscoPublicFromRaw32(mem.B(raw[:]))
		}
		box := m.pkt[len(disco.Magic)+len(src):]
		payload, ok := tp.disco.Shared(peer).Open(box)
		if !ok {
			r.Unread++
			continue
		}
		r.Opened++
		msg, err := disco.Parse(payload)
		if err != nil {
			r.Odd = append(r.Odd, fmt.Sprintf("unparseable disco message: %v", err))
			continue
		}
		dir := "to the server"
		if m.to == tp.client {
			dir = "to the client"
		}
		switch msg := msg.(type) {
		case *disco.Ping:
		case *disco.Pong:
			// A ping that arrived over the relay is answered with the
			// relay's placeholder address, which reveals nothing.
			if msg.Src.Addr() != tailcfg.DerpMagicIPAddr {
				r.Addrs = append(r.Addrs, fmt.Sprintf("pong %s reporting %v", dir, msg.Src))
			}
		case *disco.CallMeMaybe:
			for _, ap := range msg.MyNumber {
				r.Addrs = append(r.Addrs, fmt.Sprintf("call-me-maybe %s offering %v", dir, ap))
			}
		case *disco.CallMeMaybeVia:
			for _, ap := range msg.AddrPorts {
				r.Addrs = append(r.Addrs, fmt.Sprintf("call-me-maybe-via %s offering %v", dir, ap))
			}
		default:
			r.Odd = append(r.Odd, fmt.Sprintf("unexpected disco message %s: %s", dir, disco.MessageSummary(msg)))
		}
	}
	return r
}
