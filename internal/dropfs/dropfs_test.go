package dropfs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kirillleventcov/catdrop/internal/wire"
)

// TestSafeNameRefusesTraversal covers the one place a remote string would
// otherwise decide where bytes land on disk.
func TestSafeNameRefusesTraversal(t *testing.T) {
	escapes := []string{
		"../etc/passwd",
		"../../../../etc/passwd",
		"/etc/passwd",
		"..\\..\\windows\\system32\\config\\sam",
		"C:\\windows\\evil.exe",
		"subdir/file.txt",
		"..",
		".",
		"",
		"with\x00nul",
		"bell\x07name",
		"\u202e..",
		"/\u202e",
	}
	for _, in := range escapes {
		got, err := SafeName(in)
		if err != nil {
			continue // refused outright, which is fine
		}
		if strings.ContainsAny(got, `/\`) || got == "." || got == ".." {
			t.Errorf("SafeName(%q) = %q, which still escapes", in, got)
		}
		if strings.ContainsRune(got, 0) {
			t.Errorf("SafeName(%q) = %q, which contains a NUL", in, got)
		}
	}

	// Traversal prefixes must be stripped down to the final component, not
	// merely rejected, so ordinary names inside them still work.
	if got, err := SafeName("../../report.pdf"); err != nil || got != "report.pdf" {
		t.Errorf(`SafeName("../../report.pdf") = %q, %v; want "report.pdf"`, got, err)
	}
	if got, err := SafeName(".bashrc"); err != nil || got != "_.bashrc" {
		t.Errorf(`SafeName(".bashrc") = %q, %v; want "_.bashrc"`, got, err)
	}
	if _, err := SafeName(strings.Repeat("a", MaxNameLen+1)); err == nil {
		t.Error("an over-long filename was accepted")
	}
	if got, err := SafeName("réport final.pdf"); err != nil || got != "réport final.pdf" {
		t.Errorf("an ordinary unicode name was mangled: %q, %v", got, err)
	}
	// A right-to-left override would make this display as "photoexe.jpg".
	if got, err := SafeName("photo\u202egpj.exe"); err != nil || got != "photogpj.exe" {
		t.Errorf(`SafeName("photo\u202egpj.exe") = %q, %v; want "photogpj.exe"`, got, err)
	}
	// Zero-width joiners are not bidi controls; emoji sequences survive.
	if got, err := SafeName("\U0001f468\u200d\U0001f469\u200d\U0001f467.png"); err != nil || got != "\U0001f468\u200d\U0001f469\u200d\U0001f467.png" {
		t.Errorf("an emoji ZWJ sequence was mangled: %q, %v", got, err)
	}
}

func TestBuildManifest(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.bin")
	b := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(a, bytes.Repeat([]byte("a"), wire.ChunkSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("bb"), 0o600); err != nil {
		t.Fatal(err)
	}

	m, srcs, err := BuildManifest([]string{b, a}) // deliberately out of order
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("built manifest is invalid: %v", err)
	}
	// Sorted, so file indices are stable regardless of shell glob order.
	if m.Files[0].Name != "a.bin" || m.Files[1].Name != "b.bin" {
		t.Errorf("manifest order = %q, %q; want a.bin, b.bin", m.Files[0].Name, m.Files[1].Name)
	}
	if len(srcs) != 2 || srcs[0].Path != a {
		t.Errorf("sources are not index-aligned with files: %+v", srcs)
	}
	if m.TotalSize != uint64(wire.ChunkSize+1+2) {
		t.Errorf("total size = %d", m.TotalSize)
	}
	if len(m.Files[0].Chunks) != 2 {
		t.Errorf("a.bin has %d chunk hashes, want 2", len(m.Files[0].Chunks))
	}

	if _, _, err := BuildManifest([]string{dir}); err == nil {
		t.Error("a directory was accepted as a file to send")
	}
	// Two files sharing a base name would overwrite each other on arrival.
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0o700)
	dup := filepath.Join(sub, "a.bin")
	os.WriteFile(dup, []byte("x"), 0o600)
	if _, _, err := BuildManifest([]string{a, dup}); err == nil {
		t.Error("two files with the same base name were accepted")
	}
}

// newPart builds a manifest entry plus its data for part tests.
func newPart(t *testing.T, size int) (*wire.File, []byte) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i)
	}
	chunks, n, err := wire.HashFile(bytes.NewReader(data), wire.ChunkSize)
	if err != nil {
		t.Fatal(err)
	}
	return &wire.File{Name: "f.bin", Size: n, ChunkSize: wire.ChunkSize, Chunks: chunks}, data
}

func TestPartResumeAndFinish(t *testing.T) {
	f, data := newPart(t, wire.ChunkSize*3+7)
	dir := t.TempDir()

	p, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(p.Missing()); got != 4 {
		t.Fatalf("a fresh part is missing %d chunks, want 4", got)
	}

	// Write two chunks, then close as if the connection dropped.
	for _, i := range []int{0, 2} {
		off, n := f.ChunkRange(i)
		if err := p.WriteChunk(i, data[off:off+n]); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening must recover exactly what reached the disk.
	p2, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	missing := p2.Missing()
	if len(missing) != 2 || missing[0] != 1 || missing[1] != 3 {
		t.Fatalf("resumed missing = %v, want [1 3]", missing)
	}
	if _, err := p2.Finish(); err == nil {
		t.Error("an incomplete part was finished")
	}
	for _, i := range missing {
		off, n := f.ChunkRange(i)
		if err := p2.WriteChunk(i, data[off:off+n]); err != nil {
			t.Fatal(err)
		}
	}
	final, err := p2.Finish()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Error("the finished file does not match the source")
	}
	// The sidecar must not be left behind.
	if _, err := os.Stat(filepath.Join(dir, "f.bin"+StateSuffix)); !os.IsNotExist(err) {
		t.Error("the resume sidecar survived Finish")
	}
}

// TestPartRejectsCorruptChunk covers the second reason the manifest carries
// hashes: catching a chunk that does not match, before it reaches the file.
func TestPartRejectsCorruptChunk(t *testing.T) {
	f, data := newPart(t, wire.ChunkSize*2)
	p, err := OpenPart(t.TempDir(), f)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	bad := append([]byte(nil), data[:wire.ChunkSize]...)
	bad[0] ^= 0xFF
	if err := p.WriteChunk(0, bad); err == nil {
		t.Fatal("a chunk failing its hash was written")
	}
	if p.Have(0) {
		t.Error("a rejected chunk was marked present")
	}
	// A correctly sized but wrong-length chunk is also refused.
	if err := p.WriteChunk(0, data[:10]); err == nil {
		t.Error("a short chunk was accepted")
	}
}

// TestPartDetectsDiskCorruptionOnResume is the case that justifies
// keeping chunk hashes at all: the sidecar claims a chunk, but the bytes on
// disk have since changed.
func TestPartDetectsDiskCorruptionOnResume(t *testing.T) {
	f, data := newPart(t, wire.ChunkSize*2)
	dir := t.TempDir()

	p, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.WriteChunk(0, data[:wire.ChunkSize]); err != nil {
		t.Fatal(err)
	}
	p.Sync()
	p.Close()

	// Corrupt the .part file behind the sidecar's back.
	fh, err := os.OpenFile(filepath.Join(dir, "f.bin"+PartSuffix), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteAt([]byte{0xDE, 0xAD}, 100)
	fh.Close()

	p2, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	if p2.Have(0) {
		t.Error("a corrupted chunk was trusted on resume; the sidecar was believed over the file")
	}
}

// TestPartRehashesWithoutUsableSidecar: a download killed before it wrote its
// sidecar, or whose sidecar was damaged since, still has verified chunks in
// its .part file. The file is the authority, so they must be found by
// rehashing it rather than downloaded again.
func TestPartRehashesWithoutUsableSidecar(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sidecar func(path string) // what happens to the sidecar after the crash
	}{
		{"missing", func(path string) { os.Remove(path) }},
		{"unparseable", func(path string) { os.WriteFile(path, []byte("{not json"), 0o600) }},
		{"future version", func(path string) { os.WriteFile(path, []byte(`{"v":99,"have":[0]}`), 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, data := newPart(t, wire.ChunkSize*3+7)
			dir := t.TempDir()

			p, err := OpenPart(dir, f)
			if err != nil {
				t.Fatal(err)
			}
			for _, i := range []int{0, 2} {
				off, n := f.ChunkRange(i)
				if err := p.WriteChunk(i, data[off:off+n]); err != nil {
					t.Fatal(err)
				}
			}
			p.Close()
			tc.sidecar(filepath.Join(dir, "f.bin"+StateSuffix))

			p2, err := OpenPart(dir, f)
			if err != nil {
				t.Fatal(err)
			}
			defer p2.Close()
			missing := p2.Missing()
			if len(missing) != 2 || missing[0] != 1 || missing[1] != 3 {
				t.Fatalf("after losing the sidecar, missing = %v, want [1 3]", missing)
			}
		})
	}
}

// TestPartRehashDoesNotTrustCorruptChunks: rehashing finds only chunks whose
// bytes match the manifest, so a damaged one is fetched again.
func TestPartRehashDoesNotTrustCorruptChunks(t *testing.T) {
	f, data := newPart(t, wire.ChunkSize*2)
	dir := t.TempDir()
	p, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		off, n := f.ChunkRange(i)
		if err := p.WriteChunk(i, data[off:off+n]); err != nil {
			t.Fatal(err)
		}
	}
	p.Close()
	os.Remove(filepath.Join(dir, "f.bin"+StateSuffix))
	fh, err := os.OpenFile(filepath.Join(dir, "f.bin"+PartSuffix), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteAt([]byte{0xDE, 0xAD}, wire.ChunkSize+100)
	fh.Close()

	p2, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	if !p2.Have(0) || p2.Have(1) {
		t.Errorf("after rehash, have chunk 0 = %v and chunk 1 = %v, want true and false", p2.Have(0), p2.Have(1))
	}
}

// TestPartRejectsDifferentFileWithSameName guards against interleaving two
// different transfers that happen to share a filename.
func TestPartRejectsDifferentFileWithSameName(t *testing.T) {
	dir := t.TempDir()
	f1, data1 := newPart(t, wire.ChunkSize*2)

	p, err := OpenPart(dir, f1)
	if err != nil {
		t.Fatal(err)
	}
	p.WriteChunk(0, data1[:wire.ChunkSize])
	p.Sync()
	p.Close()

	// Same name, different contents and size.
	f2, _ := newPart(t, wire.ChunkSize*3)
	p2, err := OpenPart(dir, f2)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	if len(p2.Missing()) != f2.NumChunks() {
		t.Error("state from a different file with the same name was reused")
	}
}

// TestFinishNeverOverwrites: the name comes from the sender, so a transfer
// must not be able to replace a file the recipient already had.
func TestFinishNeverOverwrites(t *testing.T) {
	f, data := newPart(t, 100)
	dir := t.TempDir()
	existing := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(existing, []byte("do not clobber"), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.WriteChunk(0, data); err != nil {
		t.Fatal(err)
	}
	final, err := p.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if final == existing {
		t.Fatal("the existing file was overwritten")
	}
	got, err := os.ReadFile(existing)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "do not clobber" {
		t.Error("the pre-existing file's contents changed")
	}
}

func TestPartHandlesEmptyFile(t *testing.T) {
	f, _ := newPart(t, 0)
	p, err := OpenPart(t.TempDir(), f)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Complete() {
		t.Fatal("an empty file is not complete with zero chunks")
	}
	if _, err := p.Finish(); err != nil {
		t.Fatalf("finishing an empty file: %v", err)
	}
}
