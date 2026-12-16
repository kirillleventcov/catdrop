package dropfs

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"

	"github.com/kirillleventcov/catdrop/internal/wire"
)

// Source is one local file being offered.
type Source struct {
	// Path is where the file lives locally. It never leaves this process.
	Path string
	// Name is what the recipient sees: the base name of a file given
	// directly, or "dir/sub/file" for one found inside a directory given as
	// dir. It is slash-separated on every platform.
	Name string
	Size uint64
}

// BuildOptions configures BuildManifest. Every field may be left zero.
type BuildOptions struct {
	// OnSkip is called for each entry inside a directory that is not sent,
	// with a short reason such as "symbolic link".
	OnSkip func(path, reason string)

	// OnHash is called as each file is hashed: done is how many of its bytes
	// have been read so far, total its size when it was listed. Hashing reads
	// every byte, so on a large tree this is the slow part.
	OnHash func(name string, done, total uint64)
}

// BuildManifest hashes each path and returns the manifest to serve plus the
// sources, index-aligned with manifest.Files.
//
// A path may be a directory, which sends every regular file beneath it under
// the directory's own name. Symlinks inside it are never followed, and they
// and anything else that is not a regular file (devices, sockets, pipes) are
// skipped and reported through OnSkip: following a link could send files
// from outside the tree the user named, or loop forever. A symlink named
// directly in paths is followed, because naming it is the user's choice.
//
// Hashing reads every byte up front, which is the cost of resumable
// transfers: without chunk hashes a reconnecting client cannot tell which
// parts of its partial file are good.
func BuildManifest(paths []string, opts BuildOptions) (*wire.Manifest, []Source, error) {
	if len(paths) == 0 {
		return nil, nil, fmt.Errorf("dropfs: no files to send")
	}

	var srcs []Source
	for _, p := range paths {
		found, err := listPath(p, opts.OnSkip)
		if err != nil {
			return nil, nil, err
		}
		srcs = append(srcs, found...)
	}

	// Sort by name so the manifest -- and therefore every file index in the
	// protocol -- is stable regardless of argument order, shell glob ordering
	// or what the filesystem's directory order happens to be.
	sort.Slice(srcs, func(i, j int) bool { return srcs[i].Name < srcs[j].Name })
	if err := checkNames(srcs); err != nil {
		return nil, nil, err
	}

	m := &wire.Manifest{V: wire.ManifestVersion, Mode: wire.ModeSend}
	for i := range srcs {
		s := &srcs[i]
		chunks, size, err := hashSource(s, opts.OnHash)
		if err != nil {
			return nil, nil, err
		}
		s.Size = size
		m.Files = append(m.Files, wire.File{
			Name:      s.Name,
			Size:      size,
			ChunkSize: wire.ChunkSize,
			Chunks:    chunks,
		})
		m.TotalSize += size
	}

	if err := m.Validate(); err != nil {
		// A manifest we built ourselves failing validation is a bug here, not
		// bad input, but serving it would push the bug onto the client.
		return nil, nil, fmt.Errorf("dropfs: built an invalid manifest: %w", err)
	}
	return m, srcs, nil
}

// listPath returns the files one argument contributes, unhashed.
func listPath(p string, onSkip func(path, reason string)) ([]Source, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("dropfs: %w", err)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, fmt.Errorf("dropfs: %w", err)
	}
	top := filepath.Base(abs)
	if top == string(filepath.Separator) || top == "." || filepath.VolumeName(abs) == abs {
		return nil, fmt.Errorf("dropfs: %s has no name to send it under; name a directory inside it", p)
	}

	switch {
	case fi.Mode().IsRegular():
		return []Source{{Path: p, Name: top}}, nil
	case !fi.IsDir():
		return nil, fmt.Errorf("dropfs: %s is not a regular file or a directory", p)
	}

	// WalkDir does not descend into a root that is itself a symlink, so
	// resolve one the user named; links found below it stay unfollowed.
	root, err := filepath.EvalSymlinks(p)
	if err != nil {
		return nil, fmt.Errorf("dropfs: %w", err)
	}
	var out []Source
	err = filepath.WalkDir(root, func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			// An unreadable subdirectory would otherwise go missing from the
			// offer without anyone noticing.
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			if onSkip != nil {
				onSkip(fp, skipReason(d.Type()))
			}
			return nil
		}
		rel, err := filepath.Rel(root, fp)
		if err != nil {
			return err
		}
		out = append(out, Source{Path: fp, Name: path.Join(top, filepath.ToSlash(rel))})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("dropfs: %w", err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("dropfs: %s contains no regular files to send", p)
	}
	return out, nil
}

func skipReason(m fs.FileMode) string {
	switch {
	case m&fs.ModeSymlink != 0:
		return "symbolic link"
	case m&fs.ModeNamedPipe != 0:
		return "named pipe"
	case m&fs.ModeSocket != 0:
		return "socket"
	case m&fs.ModeDevice != 0:
		return "device"
	default:
		return "not a regular file"
	}
}

// checkNames refuses names that cannot all arrive. srcs is sorted by name.
func checkNames(srcs []Source) error {
	names := make(map[string]bool, len(srcs))
	for _, s := range srcs {
		if names[s.Name] {
			// Two files with the same name would be indistinguishable to
			// the recipient and would overwrite each other on arrival.
			return fmt.Errorf("dropfs: more than one file is named %q; rename one", s.Name)
		}
		names[s.Name] = true
	}
	for _, s := range srcs {
		// "photos" as a file and "photos/a.jpg" need the same path to be
		// both a file and a directory on arrival.
		for dir := path.Dir(s.Name); dir != "."; dir = path.Dir(dir) {
			if names[dir] {
				return fmt.Errorf("dropfs: %q is both a file and a directory in this offer; rename one", dir)
			}
		}
	}
	return nil
}

// hashSource hashes one file, reporting progress as it reads.
func hashSource(s *Source, onHash func(name string, done, total uint64)) ([]string, uint64, error) {
	f, err := os.Open(s.Path)
	if err != nil {
		return nil, 0, fmt.Errorf("dropfs: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("dropfs: %w", err)
	}
	if !fi.Mode().IsRegular() {
		// Listed as a regular file, but replaced since.
		return nil, 0, fmt.Errorf("dropfs: %s is not a regular file", s.Path)
	}
	var r io.Reader = f
	if onHash != nil {
		total := uint64(fi.Size())
		onHash(s.Name, 0, total)
		r = &hashProgress{r: f, name: s.Name, total: total, report: onHash}
	}
	chunks, size, err := wire.HashFile(r, wire.ChunkSize)
	if err != nil {
		return nil, 0, fmt.Errorf("dropfs: hashing %s: %w", s.Path, err)
	}
	return chunks, size, nil
}

// hashProgress reports bytes as they are read for hashing.
type hashProgress struct {
	r      io.Reader
	name   string
	done   uint64
	total  uint64
	report func(name string, done, total uint64)
}

func (h *hashProgress) Read(b []byte) (int, error) {
	n, err := h.r.Read(b)
	if n > 0 {
		h.done += uint64(n)
		h.report(h.name, h.done, h.total)
	}
	return n, err
}

// ReceiveManifest returns the manifest a server in receive mode serves: no
// files, just the declared direction.
func ReceiveManifest() *wire.Manifest {
	return &wire.Manifest{V: wire.ManifestVersion, Mode: wire.ModeReceive}
}
