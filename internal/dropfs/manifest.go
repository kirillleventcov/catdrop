package dropfs

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/kirillleventcov/catdrop/internal/wire"
)

// Source is one local file being offered.
type Source struct {
	// Path is where the file lives locally. It never leaves this process.
	Path string
	// Name is what the recipient sees. It is the base name of Path.
	Name string
	Size uint64
}

// BuildManifest hashes each path and returns the manifest to serve plus the
// sources, index-aligned with manifest.Files.
//
// Hashing reads every byte up front, which is the cost of resumable
// transfers: without chunk hashes a reconnecting client cannot tell which
// parts of its partial file are good.
func BuildManifest(paths []string) (*wire.Manifest, []Source, error) {
	if len(paths) == 0 {
		return nil, nil, fmt.Errorf("dropfs: no files to send")
	}
	// Sort so the manifest -- and therefore every file index in the protocol
	// -- is stable regardless of shell glob ordering.
	paths = append([]string(nil), paths...)
	sort.Strings(paths)

	m := &wire.Manifest{V: wire.ManifestVersion, Mode: wire.ModeSend}
	var srcs []Source
	seen := map[string]bool{}

	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, nil, fmt.Errorf("dropfs: %w", err)
		}
		if fi.IsDir() {
			return nil, nil, fmt.Errorf("dropfs: %s is a directory; catdrop sends files, "+
				"so archive it first (tar/zip) and send that", p)
		}
		if !fi.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("dropfs: %s is not a regular file", p)
		}
		name := filepath.Base(p)
		if seen[name] {
			// Two files with the same base name would be indistinguishable to
			// the recipient and would overwrite each other on arrival.
			return nil, nil, fmt.Errorf("dropfs: more than one file is named %q; rename one", name)
		}
		seen[name] = true

		f, err := os.Open(p)
		if err != nil {
			return nil, nil, fmt.Errorf("dropfs: %w", err)
		}
		chunks, size, err := wire.HashFile(f, wire.ChunkSize)
		f.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("dropfs: hashing %s: %w", p, err)
		}

		m.Files = append(m.Files, wire.File{
			Name:      name,
			Size:      size,
			ChunkSize: wire.ChunkSize,
			Chunks:    chunks,
		})
		m.TotalSize += size
		srcs = append(srcs, Source{Path: p, Name: name, Size: size})
	}

	if err := m.Validate(); err != nil {
		// A manifest we built ourselves failing validation is a bug here, not
		// bad input, but serving it would push the bug onto the client.
		return nil, nil, fmt.Errorf("dropfs: built an invalid manifest: %w", err)
	}
	return m, srcs, nil
}

// ReceiveManifest returns the manifest a server in receive mode serves: no
// files, just the declared direction.
func ReceiveManifest() *wire.Manifest {
	return &wire.Manifest{V: wire.ManifestVersion, Mode: wire.ModeReceive}
}
