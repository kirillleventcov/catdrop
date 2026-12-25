package wire

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)

	cases := []struct {
		t Type
		p []byte
	}{
		{TypeOK, nil},
		{TypeErr, []byte("nope")},
		{TypeData, bytes.Repeat([]byte{0xAB}, MaxDataFrame)},
		{TypeEnd, nil},
	}
	for _, c := range cases {
		if err := w.WriteFrame(c.t, c.p); err != nil {
			t.Fatalf("WriteFrame(%v): %v", c.t, err)
		}
	}

	r := NewReader(&buf)
	for _, c := range cases {
		gt, gp, err := r.ReadFrame()
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if gt != c.t {
			t.Errorf("type = %v, want %v", gt, c.t)
		}
		if !bytes.Equal(gp, c.p) {
			t.Errorf("%v payload: got %d bytes, want %d", c.t, len(gp), len(c.p))
		}
	}
	if _, _, err := r.ReadFrame(); !errors.Is(err, io.EOF) {
		t.Errorf("after the last frame, got %v, want io.EOF", err)
	}
}

// TestOversizedFrameRejectedBeforeAllocating is the property that matters for
// a hostile peer: a huge declared length must be refused from the header
// alone, without reading or reserving the body.
func TestOversizedFrameRejectedBeforeAllocating(t *testing.T) {
	// A DATA header claiming 4 GiB, with no body behind it at all.
	hdr := []byte{byte(TypeData), 0xFF, 0xFF, 0xFF, 0xFF}
	r := NewReader(bytes.NewReader(hdr))
	_, _, err := r.ReadFrame()
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("got %v, want a protocol error", err)
	}
	if !strings.Contains(err.Error(), "cap is") {
		t.Errorf("error should name the cap, got: %v", err)
	}
}

func TestControlFrameCapIsSmallerThanData(t *testing.T) {
	if MaxControlFrame >= MaxDataFrame {
		t.Fatal("control frames must be capped below data frames")
	}
	var buf bytes.Buffer
	w := NewWriter(&buf)
	err := w.WriteFrame(TypeErr, make([]byte, MaxControlFrame+1))
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("writing an oversized control frame: got %v, want a protocol error", err)
	}
}

// TestTruncatedFrameIsNotEOF guards the distinction that keeps a cut-short
// transfer from looking like a complete one.
func TestTruncatedFrameIsNotEOF(t *testing.T) {
	var buf bytes.Buffer
	NewWriter(&buf).WriteFrame(TypeData, []byte("0123456789"))
	truncated := buf.Bytes()[:HeaderSize+4]

	r := NewReader(bytes.NewReader(truncated))
	_, _, err := r.ReadFrame()
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestHelloRoundTrip(t *testing.T) {
	h := Hello{Version: Version, PeerKey: []byte("an-opaque-identity")}
	copy(h.Secret[:], bytes.Repeat([]byte{7}, SecretSize))

	got, err := DecodeHello(EncodeHello(h))
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != h.Version || got.Secret != h.Secret || !bytes.Equal(got.PeerKey, h.PeerKey) {
		t.Errorf("round trip changed the HELLO: %+v vs %+v", got, h)
	}

	// A HELLO with no identity is legal: the peer just gets the weaker path.
	bare := Hello{Version: Version}
	got, err = DecodeHello(EncodeHello(bare))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.PeerKey) != 0 {
		t.Errorf("PeerKey = %q, want empty", got.PeerKey)
	}

	if _, err := DecodeHello([]byte{1, 2, 3}); !errors.Is(err, ErrProtocol) {
		t.Errorf("short HELLO: got %v, want a protocol error", err)
	}
}

func TestGetRoundTrip(t *testing.T) {
	g := Get{FileIndex: 3, Offset: 1 << 40, Length: 4096}
	got, err := DecodeGet(EncodeGet(g))
	if err != nil {
		t.Fatal(err)
	}
	if got != g {
		t.Errorf("got %+v, want %+v", got, g)
	}
	if _, err := DecodeGet(make([]byte, 19)); !errors.Is(err, ErrProtocol) {
		t.Errorf("short GET: got %v, want a protocol error", err)
	}
}

func TestPutBeginRoundTrip(t *testing.T) {
	pb := PutBegin{Name: "réport final.pdf", Size: 1 << 33}
	got, err := DecodePutBegin(EncodePutBegin(pb))
	if err != nil {
		t.Fatal(err)
	}
	if got != pb {
		t.Errorf("got %+v, want %+v", got, pb)
	}

	// The size is the trailing 8 bytes, so a name containing bytes that look
	// like a length must still survive.
	tricky := PutBegin{Name: "\x00\x01\x02 not a length", Size: 1}
	got, err = DecodePutBegin(EncodePutBegin(tricky))
	if err != nil {
		t.Fatal(err)
	}
	if got != tricky {
		t.Errorf("got %+v, want %+v", got, tricky)
	}

	if _, err := DecodePutBegin([]byte{1}); !errors.Is(err, ErrProtocol) {
		t.Errorf("short PUT_BEGIN: got %v, want a protocol error", err)
	}
	// Invalid UTF-8 in a filename is refused at the frame layer.
	bad := append([]byte{0xff, 0xfe}, make([]byte, 8)...)
	if _, err := DecodePutBegin(bad); !errors.Is(err, ErrProtocol) {
		t.Errorf("invalid UTF-8 name: got %v, want a protocol error", err)
	}
}

func TestManifestValidate(t *testing.T) {
	good := &Manifest{
		V:         ManifestVersion,
		Mode:      ModeSend,
		TotalSize: 3,
		Files: []File{{
			Name:      "a.txt",
			Size:      3,
			ChunkSize: ChunkSize,
			Chunks:    []string{HashChunk([]byte("abc"))},
		}},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("a valid manifest was rejected: %v", err)
	}

	tests := map[string]func(*Manifest){
		"wrong version":   func(m *Manifest) { m.V = 99 },
		"unknown mode":    func(m *Manifest) { m.Mode = "sideways" },
		"total size lies": func(m *Manifest) { m.TotalSize = 999 },
		"missing hash":    func(m *Manifest) { m.Files[0].Chunks = nil },
		"malformed hash":  func(m *Manifest) { m.Files[0].Chunks = []string{"zz"} },
		"zero chunk size": func(m *Manifest) { m.Files[0].ChunkSize = 0 },
		"oversized chunk": func(m *Manifest) { m.Files[0].ChunkSize = MaxDataFrame + 1 },
		"empty name":      func(m *Manifest) { m.Files[0].Name = "" },
	}
	for name, mutate := range tests {
		m := *good
		m.Files = append([]File(nil), good.Files...)
		m.Files[0].Chunks = append([]string(nil), good.Files[0].Chunks...)
		mutate(&m)
		if err := m.Validate(); err == nil {
			t.Errorf("%s: manifest was accepted, want rejection", name)
		}
	}
}

func TestManifestChunkGeometry(t *testing.T) {
	f := File{Size: ChunkSize*2 + 100, ChunkSize: ChunkSize}
	if got := f.NumChunks(); got != 3 {
		t.Fatalf("NumChunks = %d, want 3", got)
	}
	off, n := f.ChunkRange(2)
	if off != ChunkSize*2 || n != 100 {
		t.Errorf("last chunk = (%d, %d), want (%d, 100)", off, n, ChunkSize*2)
	}
	// A chunk index past the end must report no bytes rather than a negative
	// or wrapped length.
	if _, n := f.ChunkRange(99); n != 0 {
		t.Errorf("out-of-range chunk length = %d, want 0", n)
	}

	empty := File{Size: 0, ChunkSize: ChunkSize}
	if got := empty.NumChunks(); got != 0 {
		t.Errorf("empty file has %d chunks, want 0", got)
	}
}

func TestHashFile(t *testing.T) {
	data := bytes.Repeat([]byte("x"), ChunkSize+5)
	chunks, size, err := HashFile(bytes.NewReader(data), ChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	if size != uint64(len(data)) {
		t.Errorf("size = %d, want %d", size, len(data))
	}
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks, want 2", len(chunks))
	}
	if chunks[0] != HashChunk(data[:ChunkSize]) || chunks[1] != HashChunk(data[ChunkSize:]) {
		t.Error("chunk hashes do not match a direct hash of the same ranges")
	}
}

// TestManifestEncodesEmptyLists: the browser turned down every offer with an
// empty file in it, and every inbox, for having null where a list belongs.
func TestManifestEncodesEmptyLists(t *testing.T) {
	inbox := &Manifest{V: ManifestVersion, Mode: ModeReceive}
	empty := &Manifest{V: ManifestVersion, Mode: ModeSend, Files: []File{{Name: "empty", ChunkSize: ChunkSize}}}
	for _, m := range []*Manifest{inbox, empty} {
		b, err := m.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "null") {
			t.Errorf("%s manifest has a null in it: %s", m.Mode, b)
		}
	}
	if empty.Files[0].Chunks != nil {
		t.Error("Encode changed the manifest it was given")
	}
}

func TestManifestEncodeDecode(t *testing.T) {
	m := &Manifest{
		V: ManifestVersion, Mode: ModeSend, TotalSize: 3,
		Files: []File{{Name: "a", Size: 3, ChunkSize: ChunkSize, Chunks: []string{HashChunk([]byte("abc"))}}},
	}
	b, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeManifest(b)
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalSize != m.TotalSize || got.Files[0].Name != "a" {
		t.Errorf("round trip changed the manifest: %+v", got)
	}
	// An invalid manifest must be rejected on the way in, not just on the way
	// out: it is peer-supplied and steers the client's file layout.
	if _, err := DecodeManifest([]byte(`{"v":1,"mode":"send","total_size":7}`)); err == nil {
		t.Error("a manifest whose total size disagrees with its files was accepted")
	}
}
