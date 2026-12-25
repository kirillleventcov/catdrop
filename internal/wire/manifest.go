package wire

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"

	"lukechampine.com/blake3"
)

// Mode is the direction of a session, as declared by the manifest.
type Mode string

const (
	// ModeSend means the server is offering files for the client to download.
	ModeSend Mode = "send"
	// ModeReceive means the server is accepting files the client uploads.
	ModeReceive Mode = "receive"
)

// ManifestVersion is the manifest schema version.
const ManifestVersion = 1

// Manifest describes what a session is offering or accepting. It is the JSON
// payload of the server's MANIFEST_RES frame.
type Manifest struct {
	V         int    `json:"v"`
	Files     []File `json:"files"`
	TotalSize uint64 `json:"total_size"`
	Mode      Mode   `json:"mode"`
}

// File is one entry in a Manifest.
type File struct {
	// Name is a relative, slash-separated path: "a.jpg", or "photos/a.jpg"
	// for a file sent as part of a directory. It is the peer's claim and is
	// not a safe path until the receiving side has run it through
	// dropfs.SafePath.
	Name      string `json:"name"`
	Size      uint64 `json:"size"`
	ChunkSize uint64 `json:"chunk_size"`

	// Chunks holds the BLAKE3 hash of each chunk, hex encoded.
	//
	// WireGuard already guarantees integrity in transit, so these are not
	// there to catch a tampered wire. They exist for resume: a client that
	// reconnects to a half-written .part file verifies which chunks it
	// actually has, which also catches local disk corruption.
	Chunks []string `json:"chunks"`
}

// NumChunks returns the number of chunks f is divided into.
func (f *File) NumChunks() int {
	if f.ChunkSize == 0 {
		return 0
	}
	n := f.Size / f.ChunkSize
	if f.Size%f.ChunkSize != 0 {
		n++
	}
	return int(n)
}

// ChunkRange returns the byte range of chunk i within f.
func (f *File) ChunkRange(i int) (offset, length uint64) {
	offset = uint64(i) * f.ChunkSize
	if offset >= f.Size {
		return f.Size, 0
	}
	length = min(f.ChunkSize, f.Size-offset)
	return offset, length
}

// Validate checks that m is internally consistent. Both sides run it: the
// server before serving a manifest it built, the client on every manifest it
// receives, because a manifest is the one place where a peer's claims steer
// the client's allocations and file layout.
func (m *Manifest) Validate() error {
	if m.V != ManifestVersion {
		return fmt.Errorf("manifest version %d, want %d", m.V, ManifestVersion)
	}
	switch m.Mode {
	case ModeSend, ModeReceive:
	default:
		return fmt.Errorf("manifest mode %q is not %q or %q", m.Mode, ModeSend, ModeReceive)
	}
	var total uint64
	for i := range m.Files {
		f := &m.Files[i]
		if f.Name == "" {
			return fmt.Errorf("file %d has an empty name", i)
		}
		if m.Mode == ModeSend {
			if f.ChunkSize == 0 {
				return fmt.Errorf("file %d (%q) has chunk_size 0", i, f.Name)
			}
			if f.ChunkSize > MaxDataFrame {
				return fmt.Errorf("file %d (%q) chunk_size %d exceeds the %d byte DATA cap",
					i, f.Name, f.ChunkSize, MaxDataFrame)
			}
			if got, want := len(f.Chunks), f.NumChunks(); got != want {
				return fmt.Errorf("file %d (%q) has %d chunk hashes, want %d", i, f.Name, got, want)
			}
			for j, h := range f.Chunks {
				if _, err := hex.DecodeString(h); err != nil || len(h) != 2*HashSize {
					return fmt.Errorf("file %d (%q) chunk %d has a malformed hash", i, f.Name, j)
				}
			}
		}
		// Overflow-safe: total only ever grows, so a wrap would make it shrink.
		if total+f.Size < total {
			return fmt.Errorf("manifest total size overflows")
		}
		total += f.Size
	}
	if m.TotalSize != total {
		return fmt.Errorf("manifest total_size is %d, sum of files is %d", m.TotalSize, total)
	}
	return nil
}

// MarshalJSON-free encode/decode helpers, so callers never have to remember
// that the manifest travels as JSON inside a frame.

// Encode serializes m for a MANIFEST_RES frame.
//
// Lists with nothing in them are written as [] and never as null, which is
// what encoding/json makes of a nil slice. An inbox has no files and an empty
// file has no chunks, and a client in another language looks for a list.
func (m *Manifest) Encode() ([]byte, error) {
	out := *m
	out.Files = make([]File, len(m.Files))
	for i, f := range m.Files {
		if f.Chunks == nil {
			f.Chunks = []string{}
		}
		out.Files[i] = f
	}
	b, err := json.Marshal(&out)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxManifestFrame {
		return nil, fmt.Errorf("manifest is %d bytes, cap is %d: too many files or too small a chunk size",
			len(b), MaxManifestFrame)
	}
	return b, nil
}

// DecodeManifest parses and validates a MANIFEST_RES payload.
func DecodeManifest(p []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(p, &m); err != nil {
		return nil, fmt.Errorf("parsing manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}
	return &m, nil
}

// HashSize is the length in bytes of a chunk hash.
const HashSize = 32

// HashChunk returns the hex-encoded BLAKE3 hash of b.
func HashChunk(b []byte) string {
	sum := blake3.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// HashFile reads r to EOF in chunkSize pieces, returning each piece's hash
// and the total byte count. It is how the sender builds a manifest entry.
func HashFile(r io.Reader, chunkSize uint64) (chunks []string, size uint64, err error) {
	buf := make([]byte, chunkSize)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			chunks = append(chunks, HashChunk(buf[:n]))
			size += uint64(n)
		}
		switch {
		case err == nil:
			continue
		case err == io.EOF || err == io.ErrUnexpectedEOF:
			return chunks, size, nil
		default:
			return nil, 0, err
		}
	}
}
