package dropfs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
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

// TestSafePath covers nested names: the same per-component rules as
// SafeName, applied to every component of a relative path, with traversal
// refused outright rather than flattened away.
func TestSafePath(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string // "" means an error is expected
	}{
		// Ordinary nested names pass through unchanged.
		{"photos/2024/beach.jpg", "photos/2024/beach.jpg"},
		{"file.txt", "file.txt"},
		{"réport final.pdf", "réport final.pdf"},
		{"a/b/c/d/e/f.txt", "a/b/c/d/e/f.txt"},

		// Separators and redundant components.
		{`photos\2024\beach.jpg`, "photos/2024/beach.jpg"},
		{"/etc/passwd", "etc/passwd"},
		{"///abs//path/", "abs/path"},
		{"./a/./b", "a/b"},
		{`C:\windows\evil.exe`, "C_/windows/evil.exe"},
		{`\\server\share\f.txt`, "server/share/f.txt"},

		// Traversal is refused, never silently flattened.
		{"..", ""},
		{"../etc/passwd", ""},
		{"a/../../etc/passwd", ""},
		{"a/b/..", ""},
		{`..\..\windows\system32`, ""},
		{`a\..\b`, ""},
		// Windows drops trailing dots and spaces, so these are ".." there.
		{"a/.. /b", ""},
		{"a/... /b", ""},
		{"a/..../b", ""},
		// A bidi control cannot disguise a traversal component.
		{"a/\u202e../b", ""},

		// Names that resolve to nothing.
		{"", ""},
		{".", ""},
		{"/", ""},
		{"./", ""},
		{`\`, ""},

		// Per-component rules.
		{"dir/.hidden", "dir/_.hidden"},
		{".git/config", "_.git/config"},
		{"a/photo\u202egpj.exe", "a/photogpj.exe"},
		{"a/with\x00nul", ""},
		{"bell\x07/name", ""},
		{"a/" + strings.Repeat("x", MaxNameLen+1), ""},
		{"a/" + strings.Repeat("x", MaxNameLen), "a/" + strings.Repeat("x", MaxNameLen)},

		// Windows hazards.
		{"CON", "_CON"},
		{"dir/con.txt", "dir/_con.txt"},
		{"dir/Nul.tar.gz", "dir/_Nul.tar.gz"},
		{"aux/f", "_aux/f"},
		{"COM1/lpt9.log", "_COM1/_lpt9.log"},
		{"prn ", "_prn"},
		{"COM0", "COM0"},
		{"CONSOLE.txt", "CONSOLE.txt"},
		{"connect", "connect"},
		{`a<b>c:d"e|f?g*h`, "a_b_c_d_e_f_g_h"},
		{"name. . ", "name"},
		{"dir./file ", "dir/file"},
	} {
		got, err := SafePath(tc.in)
		if tc.want == "" {
			if err == nil {
				t.Errorf("SafePath(%q) = %q, want an error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("SafePath(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

// TestSafePathCaps: a peer cannot make a path arbitrarily long or deep.
func TestSafePathCaps(t *testing.T) {
	deep := strings.Repeat("d/", MaxPathDepth-1) + "f"
	if _, err := SafePath(deep); err != nil {
		t.Errorf("a path exactly %d components deep was refused: %v", MaxPathDepth, err)
	}
	if _, err := SafePath("d/" + deep); err == nil {
		t.Errorf("a path %d components deep was accepted", MaxPathDepth+1)
	}
	// Redundant components do not count towards the depth.
	if _, err := SafePath(strings.Repeat("./", MaxPathDepth) + deep); err != nil {
		t.Errorf("dot components counted towards the depth: %v", err)
	}

	long := strings.Repeat(strings.Repeat("x", 200)+"/", 20) + "f" // 4021 bytes
	if _, err := SafePath(long); err != nil {
		t.Errorf("a %d-byte path was refused: %v", len(long), err)
	}
	if _, err := SafePath(strings.Repeat("x", 100) + "/" + long); err == nil {
		t.Error("a path over the length cap was accepted")
	}
	// The cap applies to the result too: the "_" prefixes add bytes.
	comp := "." + strings.Repeat("x", 62)
	grown := strings.Repeat(comp+"/", MaxPathDepth-1) + comp
	if len(grown) > MaxPathLen {
		t.Fatalf("test input is %d bytes; it must start under the cap", len(grown))
	}
	if got, err := SafePath(grown); err == nil {
		t.Errorf("SafePath returned %d bytes, over the %d cap", len(got), MaxPathLen)
	}
}

// TestSafePathNeverEscapes throws hostile inputs at SafePath and checks the
// invariant that matters, whatever the exact output: joined under a
// directory, the result stays inside it.
func TestSafePathNeverEscapes(t *testing.T) {
	dir := filepath.FromSlash("/srv/drop")
	for _, in := range []string{
		"../x", "a/../../x", `..\x`, "/../x", "./../x", "a/./../../x", "....//x",
		". ./x", "x/. .", "\u202e../x", "../\u202e", "%2e%2e/x", "..%2fx",
	} {
		got, err := SafePath(in)
		if err != nil {
			continue
		}
		joined := filepath.Join(dir, filepath.FromSlash(got))
		rel, err := filepath.Rel(dir, joined)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == "." {
			t.Errorf("SafePath(%q) = %q, which lands at %s, outside %s", in, got, joined, dir)
		}
	}
}

func TestSafeNameWindowsHazards(t *testing.T) {
	for in, want := range map[string]string{
		"CON":          "_CON",
		"lpt1.txt":     "_lpt1.txt",
		"a:b":          "a_b",
		"report.pdf. ": "report.pdf",
		"x/nul":        "_nul",
	} {
		if got, err := SafeName(in); err != nil || got != want {
			t.Errorf("SafeName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := SafeName("..."); err == nil {
		t.Error(`SafeName("...") was accepted; Windows reads it as nothing`)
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

	m, srcs, err := BuildManifest([]string{b, a}, BuildOptions{}) // deliberately out of order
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

	// Two files sharing a base name would overwrite each other on arrival.
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0o700)
	dup := filepath.Join(sub, "a.bin")
	os.WriteFile(dup, []byte("x"), 0o600)
	if _, _, err := BuildManifest([]string{a, dup}, BuildOptions{}); err == nil {
		t.Error("two files with the same base name were accepted")
	}
}

// writeTree creates files (slash-separated names relative to root) with the
// given contents.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBuildManifestDirectory(t *testing.T) {
	root := t.TempDir()
	photos := filepath.Join(root, "a", "b", "photos")
	writeTree(t, photos, map[string]string{
		"beach.jpg":        "sand",
		"2024/june/x.jpg":  "xx",
		"2024/june/y.jpg":  "yyy",
		"2024/empty.txt":   "",
		"z/deep/er/f.txt":  "f",
		".hidden/inner.md": "h",
	})
	os.MkdirAll(filepath.Join(photos, "nothing", "here"), 0o700) // yields no files, and that is fine inside a tree
	loose := filepath.Join(root, "notes.txt")
	writeTree(t, root, map[string]string{"notes.txt": "n"})

	if err := os.Symlink("/etc/passwd", filepath.Join(photos, "link-to-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(photos, "2024", "link-to-dir")); err != nil {
		t.Fatal(err)
	}

	var skipped []string
	var hashed []string
	m, srcs, err := BuildManifest([]string{photos, loose}, BuildOptions{
		OnSkip: func(path, reason string) { skipped = append(skipped, filepath.Base(path)+": "+reason) },
		OnHash: func(name string, done, total uint64) {
			if done == total {
				hashed = append(hashed, name)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for i, f := range m.Files {
		names = append(names, f.Name)
		if srcs[i].Name != f.Name {
			t.Errorf("source %d is named %q, manifest says %q", i, srcs[i].Name, f.Name)
		}
		b, err := os.ReadFile(srcs[i].Path)
		if err != nil {
			t.Fatal(err)
		}
		if uint64(len(b)) != f.Size || srcs[i].Size != f.Size {
			t.Errorf("%s: source is %d bytes, manifest says %d", f.Name, len(b), f.Size)
		}
	}
	want := []string{
		"notes.txt",
		"photos/.hidden/inner.md",
		"photos/2024/empty.txt",
		"photos/2024/june/x.jpg",
		"photos/2024/june/y.jpg",
		"photos/beach.jpg",
		"photos/z/deep/er/f.txt",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Errorf("manifest names =\n  %q\nwant\n  %q", names, want)
	}
	if strings.Join(hashed, ",") != strings.Join(want, ",") {
		t.Errorf("hash progress completed for %q, want every file in order", hashed)
	}
	if len(skipped) != 2 {
		t.Errorf("skipped = %q, want both symlinks reported", skipped)
	}
	for _, s := range skipped {
		if !strings.Contains(s, "link-to-") {
			t.Errorf("unexpected skip %q", s)
		}
	}

	// The same tree built again yields the same manifest: file indices are
	// the protocol's addressing, so they must not depend on anything else.
	m2, _, err := BuildManifest([]string{loose, photos}, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range m.Files {
		if m.Files[i].Name != m2.Files[i].Name {
			t.Fatalf("manifest order changed between builds at %d: %q vs %q", i, m.Files[i].Name, m2.Files[i].Name)
		}
	}
}

func TestBuildManifestDirectoryErrors(t *testing.T) {
	root := t.TempDir()

	empty := filepath.Join(root, "empty")
	os.MkdirAll(filepath.Join(empty, "sub"), 0o700)
	os.Symlink("/etc/passwd", filepath.Join(empty, "sub", "link"))
	_, _, err := BuildManifest([]string{empty}, BuildOptions{})
	if err == nil || !strings.Contains(err.Error(), empty) {
		t.Errorf("a directory with no regular files gave %v; want an error naming it", err)
	}

	// photos/a.jpg from a directory, and a loose file also named photos/a.jpg
	// cannot both arrive.
	one := filepath.Join(root, "one", "photos")
	writeTree(t, one, map[string]string{"a.jpg": "1"})
	two := filepath.Join(root, "two", "photos")
	writeTree(t, two, map[string]string{"a.jpg": "2"})
	if _, _, err := BuildManifest([]string{one, two}, BuildOptions{}); err == nil {
		t.Error("two directories with the same name were accepted")
	}

	// A file named "photos" next to a directory named "photos" would need
	// the same path to be both on arrival.
	clash := filepath.Join(root, "three")
	writeTree(t, clash, map[string]string{"photos": "i am a file"})
	if _, _, err := BuildManifest([]string{one, filepath.Join(clash, "photos")}, BuildOptions{}); err == nil {
		t.Error("a file and a directory with the same name were accepted")
	}
}

// TestBuildManifestFollowsSymlinkedArgument: a symlink named on the command
// line is the user's explicit choice, unlike one found inside a tree.
func TestBuildManifestFollowsSymlinkedArgument(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	writeTree(t, real, map[string]string{"f.txt": "f"})
	link := filepath.Join(root, "shared")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	m, _, err := BuildManifest([]string{link}, BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 1 || m.Files[0].Name != "shared/f.txt" {
		t.Errorf("files = %+v, want shared/f.txt", m.Files)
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

// TestPartNestedName: a nested name lands in matching sub-directories, with
// its .part file and sidecar beside the final path, and resumes from there.
func TestPartNestedName(t *testing.T) {
	f, data := newPart(t, wire.ChunkSize*2+3)
	f.Name = "photos/2024/f.bin"
	dir := t.TempDir()

	p, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	off, n := f.ChunkRange(0)
	if err := p.WriteChunk(0, data[off:off+n]); err != nil {
		t.Fatal(err)
	}
	p.Close()

	sub := filepath.Join(dir, "photos", "2024")
	for _, name := range []string{"f.bin" + PartSuffix, "f.bin" + StateSuffix} {
		if _, err := os.Stat(filepath.Join(sub, name)); err != nil {
			t.Errorf("%s is not beside the final path: %v", name, err)
		}
	}
	fi, err := os.Stat(sub)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("created directory has mode %v; want it private", perm)
	}

	p2, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := p2.Missing(); len(got) != 2 || got[0] != 1 {
		t.Fatalf("resumed missing = %v, want [1 2]", got)
	}
	for _, i := range p2.Missing() {
		off, n := f.ChunkRange(i)
		if err := p2.WriteChunk(i, data[off:off+n]); err != nil {
			t.Fatal(err)
		}
	}
	final, err := p2.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(sub, "f.bin"); final != want {
		t.Errorf("finished at %s, want %s", final, want)
	}
	if got, _ := os.ReadFile(final); !bytes.Equal(got, data) {
		t.Error("the finished file does not match the source")
	}

	// A second copy of the same nested name is made unique per file, inside
	// the same directory: the existing directory is reused, never renamed.
	p3, err := OpenPart(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.NumChunks() {
		off, n := f.ChunkRange(i)
		p3.WriteChunk(i, data[off:off+n])
	}
	final2, err := p3.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(sub, "f (2).bin"); final2 != want {
		t.Errorf("second copy finished at %s, want %s", final2, want)
	}
}

// TestPartRefusesEscapes: a manifest name cannot steer a write outside dir,
// whether by traversal or through a symlink already inside it.
func TestPartRefusesEscapes(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	f, _ := newPart(t, 10)

	for _, name := range []string{"../escape.bin", "a/../../escape.bin", `..\escape.bin`} {
		f.Name = name
		if p, err := OpenPart(dir, f); err == nil {
			p.Close()
			t.Errorf("OpenPart accepted %q", name)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("something was written outside: %v", entries)
	}

	// The recipient's directory holds a symlink the sender can name.
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	f.Name = "link/f.bin"
	if p, err := OpenPart(dir, f); err == nil {
		p.Close()
		t.Error("OpenPart wrote through a symlinked directory")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("something was written through the symlink: %v", entries)
	}

	// A file where a directory is needed is an error, not a replacement.
	if err := os.WriteFile(filepath.Join(dir, "plain"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.Name = "plain/f.bin"
	if p, err := OpenPart(dir, f); err == nil {
		p.Close()
		t.Error("OpenPart replaced a file with a directory")
	}
}

// TestUniquePathTreatsDanglingSymlinkAsTaken: renaming over a symlink would
// replace it, so a dangling one counts as an existing file.
func TestUniquePathTreatsDanglingSymlinkAsTaken(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "f.bin")); err != nil {
		t.Fatal(err)
	}
	got, err := UniquePath(dir, "f.bin")
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(dir, "f (2).bin") {
		t.Errorf("UniquePath = %s, want f (2).bin", got)
	}
	if _, err := UniquePath(dir, "../f.bin"); err == nil {
		t.Error("UniquePath accepted a name outside dir")
	}
}

func TestMkdirParents(t *testing.T) {
	dir := t.TempDir()
	got, err := MkdirParents(dir, "a/b/c.txt")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "a", "b", "c.txt"); got != want {
		t.Errorf("MkdirParents = %s, want %s", got, want)
	}
	if fi, err := os.Stat(filepath.Join(dir, "a", "b")); err != nil || !fi.IsDir() {
		t.Errorf("parent directory not created: %v", err)
	}
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Error("MkdirParents created the file itself")
	}
	for _, bad := range []string{"../x", "", "/abs/x", "a/../../x"} {
		if _, err := MkdirParents(dir, bad); err == nil {
			t.Errorf("MkdirParents accepted %q", bad)
		}
	}
}

// TestSafePathVectors checks the vectors web/src/names.ts is checked against
// too, so the browser and the CLI cannot drift apart on where a file lands.
func TestSafePathVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "path-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Paths []struct {
			In  string  `json:"in"`
			Out *string `json:"out"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Paths) == 0 {
		t.Fatal("no path vectors")
	}
	for _, c := range v.Paths {
		got, err := SafePath(c.In)
		switch {
		case c.Out == nil && err == nil:
			t.Errorf("SafePath(%q) = %q, want an error", c.In, got)
		case c.Out != nil && (err != nil || got != *c.Out):
			t.Errorf("SafePath(%q) = %q, %v; want %q", c.In, got, err, *c.Out)
		}
	}
}

// TestPartRefusesSymlinks: a link sitting where a download's working files
// go is not written through.
func TestPartRefusesSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("making a symbolic link needs a privilege on Windows")
	}
	data := bytes.Repeat([]byte("x"), 1000)
	f := wire.File{Name: "report.pdf", Size: uint64(len(data)), ChunkSize: wire.ChunkSize,
		Chunks: []string{wire.HashChunk(data)}}
	for _, suffix := range []string{PartSuffix, StateSuffix} {
		dir := t.TempDir()
		victim := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(victim, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(dir, f.Name+suffix)); err != nil {
			t.Fatal(err)
		}
		p, err := OpenPart(dir, &f)
		if err == nil {
			err = p.WriteChunk(0, data)
			p.Close()
		}
		// The .part file is the download, so a link there stops it. The
		// record of progress is only a convenience: failing to write it
		// costs a rehash on resume, and the download goes on.
		if err == nil && suffix == PartSuffix {
			t.Errorf("a download wrote through a symbolic link at %s", f.Name+suffix)
		}
		if b, _ := os.ReadFile(victim); string(b) != "precious" {
			t.Errorf("the file behind the link at %s was changed to %q", f.Name+suffix, b)
		}
	}
}
