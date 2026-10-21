// Package dropfs is catdrop's file layer: building manifests from local files,
// and writing received files with resumable partial state.
package dropfs

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxNameLen caps a peer-supplied filename. Most filesystems stop at 255
// bytes for a single component.
const MaxNameLen = 255

// SafeName reduces a peer-supplied filename to a single safe path component.
//
// The name in a manifest or a PUT_BEGIN frame is chosen by the peer, and the
// peer is only as trusted as whoever holds the invitation. It never reaches
// the filesystem unfiltered: this is the one place where a remote string
// would otherwise decide where bytes land on disk.
func SafeName(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("dropfs: empty filename")
	}
	if len(name) > MaxNameLen {
		return "", fmt.Errorf("dropfs: filename is %d bytes, cap is %d", len(name), MaxNameLen)
	}
	if !utf8.ValidString(name) {
		return "", fmt.Errorf("dropfs: filename is not valid UTF-8")
	}
	// Take the last component under both separator conventions, so a
	// Windows-style "..\\..\\evil" cannot survive on a Unix host by having
	// its separators ignored.
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)

	// Bidirectional formatting characters reorder what follows them, so
	// "photo\u202egpj.exe" displays as "photoexe.jpg" in a file manager.
	// Dropping them changes how a name renders, never what it refers to.
	name = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, name)

	if name == "" || name == "." || name == ".." || name == "/" {
		return "", fmt.Errorf("dropfs: filename %q resolves to no file", name)
	}
	if strings.HasPrefix(name, ".") {
		// A leading dot is not a traversal risk, but writing hidden files
		// into someone's download directory is surprising. Make it visible.
		name = "_" + name
	}
	for _, r := range name {
		if r == 0 || unicode.IsControl(r) {
			return "", fmt.Errorf("dropfs: filename contains a control character")
		}
	}
	return name, nil
}
