// Package wire implements catdrop's framed binary protocol, the thing that
// runs inside the tailcat tunnel.
//
// It is deliberately not HTTP. The browser client's transport surface is a
// raw byte stream with read/write/closeWrite and no HTTP client, so speaking
// HTTP would mean reimplementing HTTP/1.1 framing, chunked encoding and Range
// parsing in JavaScript. The tunnel already provides confidentiality,
// integrity and peer authentication, so HTTP would contribute nothing but
// that parsing burden.
//
// One connection carries a sequential request/response conversation: no
// pipelining, no request IDs, no multiplexing. The browser client is
// single-stream by construction (one tailcat.Client per stream) and the CLI
// gains nothing from more.
//
// src/wire.ts mirrors this file. Keep the two in sync.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// Type is a frame type tag. Client-to-server types have the high bit clear,
// server-to-client types have it set.
type Type uint8

// Client -> server frame types.
const (
	TypeHello    Type = 0x01 // uint8 version + 32-byte session secret + opaque peer identity
	TypeManifest Type = 0x02 // empty
	TypeGet      Type = 0x03 // uint32 fileIndex + uint64 offset + uint64 length
	TypePutBegin Type = 0x04 // UTF-8 relative path + uint64 size
	TypePutData  Type = 0x05 // bytes
	TypePutEnd   Type = 0x06 // empty
	TypeDone     Type = 0x07 // empty: the client has all it came for, or has sent all it had
)

// Server -> client frame types.
const (
	TypeOK          Type = 0x81 // empty
	TypeErr         Type = 0x82 // UTF-8 message
	TypeManifestRes Type = 0x83 // JSON manifest
	TypeData        Type = 0x84 // bytes, part of the in-flight GET
	TypeEnd         Type = 0x85 // empty, terminates a DATA run
)

func (t Type) String() string {
	switch t {
	case TypeHello:
		return "HELLO"
	case TypeManifest:
		return "MANIFEST"
	case TypeGet:
		return "GET"
	case TypePutBegin:
		return "PUT_BEGIN"
	case TypePutData:
		return "PUT_DATA"
	case TypePutEnd:
		return "PUT_END"
	case TypeDone:
		return "DONE"
	case TypeOK:
		return "OK"
	case TypeErr:
		return "ERR"
	case TypeManifestRes:
		return "MANIFEST_RES"
	case TypeData:
		return "DATA"
	case TypeEnd:
		return "END"
	}
	return fmt.Sprintf("Type(0x%02x)", uint8(t))
}

// Frame size caps, enforced on both sides. A frame declaring more than its
// cap is a protocol error, not a large allocation: the length prefix is
// checked before any buffer is allocated.
const (
	// ChunkSize is the manifest chunk size and the payload size of a full
	// DATA or PUT_DATA frame. 1 MiB is the compromise between manifest size
	// and resume granularity.
	ChunkSize = 1 << 20

	// MaxDataFrame caps DATA and PUT_DATA payloads.
	MaxDataFrame = ChunkSize

	// MaxControlFrame caps every frame type that is neither bulk data nor a
	// manifest.
	MaxControlFrame = 64 << 10

	// MaxManifestFrame caps the JSON manifest.
	MaxManifestFrame = 4 << 20

	// HeaderSize is the size of the frame header: 1 type byte + 4 length bytes.
	HeaderSize = 5
)

// Version is the protocol version carried in HELLO.
const Version = 1

// SecretSize is the length of the session secret carried in HELLO.
const SecretSize = 32

// ErrProtocol is the base of every framing-level error. A peer that sends a
// frame violating the framing rules gets the connection closed, not a
// negotiation.
var ErrProtocol = errors.New("wire: protocol error")

func protoErrf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// MaxPayload returns the payload cap for frame type t.
func MaxPayload(t Type) int {
	switch t {
	case TypeData, TypePutData:
		return MaxDataFrame
	case TypeManifestRes:
		return MaxManifestFrame
	default:
		return MaxControlFrame
	}
}

// Reader reads frames from a stream. It is not safe for concurrent use; the
// protocol is sequential by design.
type Reader struct {
	r   io.Reader
	hdr [HeaderSize]byte
	// buf is reused across ReadFrame calls. Callers must not retain a
	// payload across the next ReadFrame; use ReadFrameInto or copy.
	buf []byte
}

// NewReader returns a Reader reading from r.
func NewReader(r io.Reader) *Reader { return &Reader{r: r} }

// ReadFrame reads the next frame. The returned payload aliases an internal
// buffer that the next ReadFrame call overwrites.
//
// It returns io.EOF only when the stream ends cleanly on a frame boundary.
// A stream that ends mid-frame yields io.ErrUnexpectedEOF, so a truncated
// transfer is never mistaken for a complete one.
func (r *Reader) ReadFrame() (Type, []byte, error) {
	if _, err := io.ReadFull(r.r, r.hdr[:]); err != nil {
		// ReadFull maps a clean zero-byte read to io.EOF and a short read to
		// io.ErrUnexpectedEOF, which is exactly the distinction we want.
		return 0, nil, err
	}
	t := Type(r.hdr[0])
	n := binary.BigEndian.Uint32(r.hdr[1:])
	max := MaxPayload(t)
	if n > uint32(max) {
		// Checked before allocating: an attacker cannot make us reserve 4 GiB
		// by declaring it.
		return 0, nil, protoErrf("%v frame declares %d bytes, cap is %d", t, n, max)
	}
	if int(n) > len(r.buf) {
		r.buf = make([]byte, n)
	}
	p := r.buf[:n]
	if n > 0 {
		if _, err := io.ReadFull(r.r, p); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, nil, io.ErrUnexpectedEOF
			}
			return 0, nil, err
		}
	}
	return t, p, nil
}

// Writer writes frames to a stream. It is not safe for concurrent use.
type Writer struct {
	w   io.Writer
	hdr [HeaderSize]byte
}

// NewWriter returns a Writer writing to w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// WriteFrame writes one frame. It rejects oversized payloads locally rather
// than emitting a frame the peer is required to reject.
func (w *Writer) WriteFrame(t Type, payload []byte) error {
	if max := MaxPayload(t); len(payload) > max {
		return protoErrf("%v payload is %d bytes, cap is %d", t, len(payload), max)
	}
	w.hdr[0] = byte(t)
	binary.BigEndian.PutUint32(w.hdr[1:], uint32(len(payload)))
	// Two writes rather than one concatenation: the payload for DATA frames is
	// 1 MiB and copying it to prepend 5 bytes would double the memory traffic
	// of every transfer. The underlying conn is a netstack TCP conn, which
	// coalesces.
	if _, err := w.w.Write(w.hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// --- HELLO ---

// Hello is the first frame on every connection.
//
// PeerKey was not in the original frame layout, which had HELLO carry only
// a version and a secret. It is needed because the original plan for
// recovering a peer's full transport identity -- enumerate the server's peer
// status and match on the truncated address -- does not work: tailcat's
// Status() leaves ipnstate's WantPeers unset, and both wgengine and
// magicsock skip peer enumeration entirely when it is.
//
// So the peer states its own identity here instead, and the server binds
// the claim to the connection's source address before trusting it (see
// transport.Conn.VerifyPeerKey). That keeps the strong transport-level
// lock rather than dropping to the weaker PeerID-pinning fallback.
//
// It is length-delimited by the frame, carries no transport-specific
// structure, and may be empty -- a peer whose transport has no stable
// identity still gets the bearer-secret path.
type Hello struct {
	Version uint8
	Secret  [SecretSize]byte
	PeerKey []byte
}

// EncodeHello returns the HELLO payload for h.
func EncodeHello(h Hello) []byte {
	p := make([]byte, 1+SecretSize+len(h.PeerKey))
	p[0] = h.Version
	copy(p[1:], h.Secret[:])
	copy(p[1+SecretSize:], h.PeerKey)
	return p
}

// DecodeHello parses a HELLO payload.
func DecodeHello(p []byte) (Hello, error) {
	var h Hello
	if len(p) < 1+SecretSize {
		return h, protoErrf("HELLO payload is %d bytes, want at least %d", len(p), 1+SecretSize)
	}
	h.Version = p[0]
	copy(h.Secret[:], p[1:])
	if rest := p[1+SecretSize:]; len(rest) > 0 {
		h.PeerKey = append([]byte(nil), rest...)
	}
	return h, nil
}

// --- GET ---

// Get requests a byte range of one file from the manifest.
type Get struct {
	FileIndex uint32
	Offset    uint64
	Length    uint64
}

// EncodeGet returns the GET payload for g.
func EncodeGet(g Get) []byte {
	p := make([]byte, 4+8+8)
	binary.BigEndian.PutUint32(p[0:], g.FileIndex)
	binary.BigEndian.PutUint64(p[4:], g.Offset)
	binary.BigEndian.PutUint64(p[12:], g.Length)
	return p
}

// DecodeGet parses a GET payload.
func DecodeGet(p []byte) (Get, error) {
	var g Get
	if len(p) != 20 {
		return g, protoErrf("GET payload is %d bytes, want 20", len(p))
	}
	g.FileIndex = binary.BigEndian.Uint32(p[0:])
	g.Offset = binary.BigEndian.Uint64(p[4:])
	g.Length = binary.BigEndian.Uint64(p[12:])
	return g, nil
}

// --- PUT_BEGIN ---

// PutBegin announces an incoming file in receive mode. Name is a relative,
// slash-separated path such as "photos/a.jpg", or just a filename.
type PutBegin struct {
	Name string
	Size uint64
}

// EncodePutBegin returns the PUT_BEGIN payload for pb: the UTF-8 filename
// followed by the size as a big-endian uint64.
func EncodePutBegin(pb PutBegin) []byte {
	p := make([]byte, len(pb.Name)+8)
	copy(p, pb.Name)
	binary.BigEndian.PutUint64(p[len(pb.Name):], pb.Size)
	return p
}

// DecodePutBegin parses a PUT_BEGIN payload. The size is the trailing 8
// bytes, so the filename is everything before them.
//
// The name is validated as UTF-8 here but is *not* sanitized as a path:
// that is the receiving side's job, because only it knows the destination
// directory. See dropfs.SafePath.
func DecodePutBegin(p []byte) (PutBegin, error) {
	var pb PutBegin
	if len(p) < 8 {
		return pb, protoErrf("PUT_BEGIN payload is %d bytes, want at least 8", len(p))
	}
	name := p[:len(p)-8]
	if !utf8.Valid(name) {
		return pb, protoErrf("PUT_BEGIN filename is not valid UTF-8")
	}
	pb.Name = string(name)
	pb.Size = binary.BigEndian.Uint64(p[len(p)-8:])
	return pb, nil
}
