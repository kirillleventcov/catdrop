package dropfs

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kirillleventcov/catdrop/internal/wire"
	"lukechampine.com/blake3"
)

// PartSuffix and StateSuffix name the two files a partial download uses.
const (
	PartSuffix  = ".part"
	StateSuffix = ".catdropstate"
)

// stateVersion is the sidecar schema version.
const stateVersion = 1

// state is the sidecar recording which chunks of a .part file are verified.
//
// It is an optimisation, not the source of truth. The .part file itself is
// authoritative: on resume every chunk the sidecar claims is re-hashed before
// it is trusted, which is what makes the manifest's chunk hashes worth
// carrying at all. Losing the sidecar costs a rehash, never correctness.
type state struct {
	V         int    `json:"v"`
	Name      string `json:"name"`
	Size      uint64 `json:"size"`
	ChunkSize uint64 `json:"chunk_size"`
	// Digest binds the sidecar to one specific manifest entry, so a resumed
	// download of a *different* file that happens to share a name is detected
	// rather than silently interleaved.
	Digest string `json:"manifest_digest"`
	Have   []int  `json:"have"`
}

// Part is a resumable partial download of one file.
type Part struct {
	dir      string
	name     string
	partPath string
	statPath string
	file     *wire.File
	digest   string

	f    *os.File
	have []bool
}

// manifestDigest returns a stable digest of a manifest entry's identity: its
// name, size, chunk size and every chunk hash.
func manifestDigest(f *wire.File) string {
	h := blake3.New(32, nil)
	fmt.Fprintf(h, "v1\n%s\n%d\n%d\n", f.Name, f.Size, f.ChunkSize)
	for _, c := range f.Chunks {
		io.WriteString(h, c)
		io.WriteString(h, "\n")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// OpenPart opens (or creates) the partial download of f inside dir, and
// reports which chunks are already present and verified.
//
// f.Name may be a nested path such as "photos/2024/a.jpg". The directories it
// names are created under dir, and the .part file and its sidecar sit beside
// where the finished file will land, so a half-finished tree looks like the
// tree it is becoming.
//
// Resume works within one sender session, not across sender restarts: with
// ephemeral keys the token dies with the sender process, so a later run is
// unreachable with the old invitation even though the .part file survives.
func OpenPart(dir string, f *wire.File) (*Part, error) {
	name, err := SafePath(f.Name)
	if err != nil {
		return nil, err
	}
	dest, err := MkdirParents(dir, name)
	if err != nil {
		return nil, err
	}
	p := &Part{
		dir:      dir,
		name:     name,
		partPath: dest + PartSuffix,
		statPath: dest + StateSuffix,
		file:     f,
		digest:   manifestDigest(f),
		have:     make([]bool, f.NumChunks()),
	}

	fh, err := openOwn(p.partPath, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, fmt.Errorf("dropfs: %w", err)
	}
	p.f = fh

	switch err := p.loadState(); {
	case err == nil:
	case errors.Is(err, errOtherFile):
		// The .part file belongs to another transfer that shares this name.
		// Its bytes are not this file's, so start from nothing and let new
		// chunks overwrite them; Finish truncates whatever is left over.
		p.have = make([]bool, f.NumChunks())
		os.Remove(p.statPath)
	default:
		// No sidecar, or one that cannot be read: a download killed before
		// it wrote one, or a sidecar damaged since. The .part file is the
		// authority, so rehash it rather than fetch again what is already
		// there. A fresh download has an empty .part file and skips this.
		p.have = make([]bool, f.NumChunks())
		os.Remove(p.statPath)
		if err := p.rehash(); err != nil {
			fh.Close()
			return nil, err
		}
	}
	return p, nil
}

// errOtherFile reports an intact sidecar that describes a different file.
var errOtherFile = errors.New("dropfs: sidecar describes a different file")

// rehash rebuilds the have-set from the .part file alone.
func (p *Part) rehash() error {
	fi, err := p.f.Stat()
	if err != nil {
		return fmt.Errorf("dropfs: %w", err)
	}
	if fi.Size() == 0 {
		return nil
	}
	return p.VerifyAll()
}

// loadState reads the sidecar and re-verifies every chunk it claims.
func (p *Part) loadState() error {
	b, err := os.ReadFile(p.statPath)
	if err != nil {
		return err
	}
	var st state
	if err := json.Unmarshal(b, &st); err != nil {
		return err
	}
	if st.V != stateVersion {
		return fmt.Errorf("dropfs: sidecar version %d, want %d", st.V, stateVersion)
	}
	if st.Digest != p.digest {
		return errOtherFile
	}
	for _, i := range st.Have {
		if i < 0 || i >= len(p.have) {
			return errors.New("dropfs: sidecar chunk index out of range")
		}
		ok, err := p.verifyChunk(i)
		if err != nil {
			return err
		}
		p.have[i] = ok
	}
	return nil
}

// verifyChunk re-reads chunk i from disk and compares it to the manifest.
//
// A .part file is written at offsets, so a chunk never received reads back as
// a hole of zero bytes, which fails the comparison and is correctly reported
// as missing. That is what lets the file itself be the source of truth.
func (p *Part) verifyChunk(i int) (bool, error) {
	off, n := p.file.ChunkRange(i)
	if n == 0 {
		return false, nil
	}
	buf := make([]byte, n)
	if _, err := p.f.ReadAt(buf, int64(off)); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil // short file: not received yet
		}
		return false, fmt.Errorf("dropfs: reading %s: %w", p.partPath, err)
	}
	return wire.HashChunk(buf) == p.file.Chunks[i], nil
}

// VerifyAll re-hashes the whole .part file against the manifest, ignoring the
// sidecar, and writes a fresh sidecar. OpenPart calls it when the sidecar is
// gone or unreadable.
func (p *Part) VerifyAll() error {
	for i := range p.have {
		ok, err := p.verifyChunk(i)
		if err != nil {
			return err
		}
		p.have[i] = ok
	}
	return p.saveState()
}

// Missing returns the indices of chunks still needed, in order.
func (p *Part) Missing() []int {
	var out []int
	for i, ok := range p.have {
		if !ok {
			out = append(out, i)
		}
	}
	return out
}

// Have reports whether chunk i is present and verified.
func (p *Part) Have(i int) bool { return i >= 0 && i < len(p.have) && p.have[i] }

// BytesHave returns how many verified bytes are on disk.
func (p *Part) BytesHave() uint64 {
	var n uint64
	for i, ok := range p.have {
		if ok {
			_, l := p.file.ChunkRange(i)
			n += l
		}
	}
	return n
}

// WriteChunk verifies b against the manifest and writes it at chunk i.
//
// Verification happens before the write, so a chunk that fails never reaches
// the file and never has to be un-written.
func (p *Part) WriteChunk(i int, b []byte) error {
	if i < 0 || i >= len(p.have) {
		return fmt.Errorf("dropfs: chunk index %d out of range", i)
	}
	off, n := p.file.ChunkRange(i)
	if uint64(len(b)) != n {
		return fmt.Errorf("dropfs: chunk %d is %d bytes, want %d", i, len(b), n)
	}
	if got := wire.HashChunk(b); got != p.file.Chunks[i] {
		return fmt.Errorf("dropfs: chunk %d failed its hash check", i)
	}
	if _, err := p.f.WriteAt(b, int64(off)); err != nil {
		return fmt.Errorf("dropfs: writing %s: %w", p.partPath, err)
	}
	p.have[i] = true
	return nil
}

// saveState writes the sidecar.
func (p *Part) saveState() error {
	st := state{
		V:         stateVersion,
		Name:      p.name,
		Size:      p.file.Size,
		ChunkSize: p.file.ChunkSize,
		Digest:    p.digest,
	}
	for i, ok := range p.have {
		if ok {
			st.Have = append(st.Have, i)
		}
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	fh, err := openOwn(p.statPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	_, err = fh.Write(b)
	if cerr := fh.Close(); err == nil {
		err = cerr
	}
	return err
}

// openOwn opens one of a download's own working files, refusing a symbolic
// link in its place.
//
// The names of these files follow from the name of the file being received,
// which the sender chose. In a folder someone else can write to, a link left
// under such a name would otherwise have the download written through it,
// into whatever it points at.
func openOwn(path string, flag int) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symbolic link; refusing to write through it", path)
	}
	return os.OpenFile(path, flag|oNoFollow, 0o600)
}

// Sync flushes file data and the sidecar, so an interrupted transfer resumes
// from what actually reached the disk.
func (p *Part) Sync() error {
	if err := p.f.Sync(); err != nil {
		return err
	}
	return p.saveState()
}

// Complete reports whether every chunk is present.
func (p *Part) Complete() bool {
	for _, ok := range p.have {
		if !ok {
			return false
		}
	}
	return true
}

// Finish verifies completeness, truncates to the declared size, renames the
// .part file into place and removes the sidecar. It returns the final path.
func (p *Part) Finish() (string, error) {
	if !p.Complete() {
		return "", fmt.Errorf("dropfs: %s is incomplete: %d of %d chunks missing",
			p.name, len(p.Missing()), len(p.have))
	}
	// A .part file grown by an earlier, longer version of the same name could
	// be larger than the manifest says. Truncate before publishing it.
	if err := p.f.Truncate(int64(p.file.Size)); err != nil {
		return "", fmt.Errorf("dropfs: %w", err)
	}
	if err := p.f.Sync(); err != nil {
		return "", fmt.Errorf("dropfs: %w", err)
	}
	if err := p.f.Close(); err != nil {
		return "", fmt.Errorf("dropfs: %w", err)
	}
	p.f = nil

	final, err := UniquePath(p.dir, p.name)
	if err != nil {
		return "", err
	}
	if err := os.Rename(p.partPath, final); err != nil {
		return "", fmt.Errorf("dropfs: %w", err)
	}
	os.Remove(p.statPath)
	return final, nil
}

// Close releases the file without finishing the download. The .part file and
// sidecar stay on disk so a later run can resume.
func (p *Part) Close() error {
	if p.f == nil {
		return nil
	}
	err := p.saveState()
	if cerr := p.f.Close(); err == nil {
		err = cerr
	}
	p.f = nil
	return err
}

// UniquePath returns dir/name, or dir/name (2), dir/name (3)... if taken.
// name is a slash-separated relative path as SafePath returns it, and only
// its final component is varied: an existing directory on the way is reused,
// so a tree sent twice merges rather than forking into "photos (2)".
//
// Never overwriting an existing file is deliberate: the name comes from the
// peer, and a transfer should not be able to replace something the recipient
// already had. Anything already at the path counts as taken, including a
// symlink that points nowhere, because renaming onto it would replace it.
func UniquePath(dir, name string) (string, error) {
	base, err := within(dir, name)
	if err != nil {
		return "", err
	}
	if !exists(base) {
		return base, nil
	}
	parent, file := filepath.Split(base)
	ext := filepath.Ext(file)
	stem := file[:len(file)-len(ext)]
	for i := 2; i < 1000; i++ {
		p := filepath.Join(parent, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if !exists(p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("dropfs: too many files named like %q in %s", file, parent)
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return !errors.Is(err, os.ErrNotExist)
}

// MkdirParents returns where name lands under dir, creating dir and every
// directory between them (0o700) but not the file itself. name is a
// slash-separated relative path as SafePath returns it.
//
// Each directory on the way must be a real directory. A symlink is refused
// rather than followed: the sender chooses the names, so following one would
// let it aim a write at wherever any link already in the recipient's
// directory happens to point. dir itself may be a symlink; that is the
// recipient's own choice.
func MkdirParents(dir, name string) (string, error) {
	dest, err := within(dir, name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("dropfs: %w", err)
	}
	cur := dir
	parts := strings.Split(name, "/")
	for _, c := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, c)
		switch err := os.Mkdir(cur, 0o700); {
		case err == nil:
		case errors.Is(err, os.ErrExist):
			// Lstat, not Stat: a symlink to a directory must not pass.
			fi, err := os.Lstat(cur)
			if err != nil {
				return "", fmt.Errorf("dropfs: %w", err)
			}
			if !fi.IsDir() {
				return "", fmt.Errorf("dropfs: cannot create %q: %s is in the way and is not a directory", name, cur)
			}
		default:
			return "", fmt.Errorf("dropfs: %w", err)
		}
	}
	return dest, nil
}

// within joins dir and a SafePath-clean name, and checks the result is still
// inside dir.
//
// SafePath already guarantees that, so this is defence in depth: the one
// check that holds even if a caller passes a name that never went through
// SafePath, or SafePath has a bug.
func within(dir, name string) (string, error) {
	if clean, err := SafePath(name); err != nil {
		return "", err
	} else if clean != name {
		return "", fmt.Errorf("dropfs: %q is not a clean relative path", name)
	}
	p := filepath.Join(dir, filepath.FromSlash(name))
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(rel) {
		return "", fmt.Errorf("dropfs: %q would land outside %s", name, dir)
	}
	return p, nil
}
