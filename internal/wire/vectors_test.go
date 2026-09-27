package wire

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// vectors mirrors testdata/wire-vectors.json.
type vectors struct {
	Frames []struct {
		Name       string `json:"name"`
		Type       uint8  `json:"type"`
		PayloadHex string `json:"payload_hex"`
		FrameHex   string `json:"frame_hex"`
	} `json:"frames"`
	Hello []struct {
		Name       string `json:"name"`
		Version    uint8  `json:"version"`
		SecretHex  string `json:"secret_hex"`
		PeerKeyHex string `json:"peer_key_hex"`
		PayloadHex string `json:"payload_hex"`
	} `json:"hello"`
	Get []struct {
		Name       string `json:"name"`
		FileIndex  uint32 `json:"file_index"`
		Offset     uint64 `json:"offset"`
		Length     uint64 `json:"length"`
		PayloadHex string `json:"payload_hex"`
	} `json:"get"`
	PutBegin []struct {
		Name       string `json:"name"`
		Filename   string `json:"filename"`
		Size       uint64 `json:"size"`
		PayloadHex string `json:"payload_hex"`
	} `json:"put_begin"`
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex %q in the vector file: %v", s, err)
	}
	return b
}

// TestGoldenVectors checks this implementation against the shared vectors in
// testdata/wire-vectors.json, which web/src/wire.ts is checked against too.
//
// Without a shared fixture the two implementations drift silently and the
// first symptom is a cross-client transfer that fails at HELLO.
func TestGoldenVectors(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/wire-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Frames) == 0 || len(v.Hello) == 0 || len(v.Get) == 0 || len(v.PutBegin) == 0 {
		t.Fatal("the vector file is missing sections")
	}

	for _, c := range v.Frames {
		var buf bytes.Buffer
		if err := NewWriter(&buf).WriteFrame(Type(c.Type), mustHex(t, c.PayloadHex)); err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		if got := hex.EncodeToString(buf.Bytes()); got != c.FrameHex {
			t.Errorf("%s: frame = %s, want %s", c.Name, got, c.FrameHex)
		}
	}

	for _, c := range v.Hello {
		h := Hello{Version: c.Version, PeerKey: mustHex(t, c.PeerKeyHex)}
		copy(h.Secret[:], mustHex(t, c.SecretHex))
		if got := hex.EncodeToString(EncodeHello(h)); got != c.PayloadHex {
			t.Errorf("%s: HELLO = %s, want %s", c.Name, got, c.PayloadHex)
		}
	}

	for _, c := range v.Get {
		g := Get{FileIndex: c.FileIndex, Offset: c.Offset, Length: c.Length}
		if got := hex.EncodeToString(EncodeGet(g)); got != c.PayloadHex {
			t.Errorf("%s: GET = %s, want %s", c.Name, got, c.PayloadHex)
		}
	}

	for _, c := range v.PutBegin {
		pb := PutBegin{Name: c.Filename, Size: c.Size}
		if got := hex.EncodeToString(EncodePutBegin(pb)); got != c.PayloadHex {
			t.Errorf("%s: PUT_BEGIN = %s, want %s", c.Name, got, c.PayloadHex)
		}
	}
}

// TestGoldenVectorTypeTags pins the frame type numbers the vector file
// assumes, so a renumbering fails here with a clear message.
func TestGoldenVectorTypeTags(t *testing.T) {
	for _, c := range []struct {
		got  Type
		want uint8
		name string
	}{
		{TypeHello, 0x01, "HELLO"},
		{TypeManifest, 0x02, "MANIFEST"},
		{TypeGet, 0x03, "GET"},
		{TypePutBegin, 0x04, "PUT_BEGIN"},
		{TypePutData, 0x05, "PUT_DATA"},
		{TypePutEnd, 0x06, "PUT_END"},
		{TypeOK, 0x81, "OK"},
		{TypeErr, 0x82, "ERR"},
		{TypeManifestRes, 0x83, "MANIFEST_RES"},
		{TypeData, 0x84, "DATA"},
		{TypeEnd, 0x85, "END"},
	} {
		if uint8(c.got) != c.want {
			t.Errorf("%s is 0x%02x, want 0x%02x; the wire format changed", c.name, uint8(c.got), c.want)
		}
	}
}
