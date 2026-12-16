// Package dropfs is catdrop's file layer: building manifests from local files,
// and writing received files with resumable partial state.
package dropfs

import (
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxNameLen caps one component of a peer-supplied name. Most filesystems
// stop at 255 bytes for a single component.
const MaxNameLen = 255

// MaxPathLen and MaxPathDepth cap a peer-supplied relative path as a whole.
// 4096 bytes is Linux's PATH_MAX; 64 components is far deeper than any real
// tree, and shallow enough that creating it is not a way to exhaust inodes
// or stack.
const (
	MaxPathLen   = 4096
	MaxPathDepth = 64
)

// SafeName reduces a peer-supplied filename to a single safe path component.
//
// The name in a manifest or a PUT_BEGIN frame is chosen by the peer, and the
// peer is only as trusted as whoever holds the invitation. It never reaches
// the filesystem unfiltered: this and SafePath are the only places where a
// remote string would otherwise decide where bytes land on disk.
//
// Any directory part is discarded, traversal included, so only the final
// component survives. SafePath keeps the directories instead.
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
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "/" || name == "." || name == ".." {
		return "", fmt.Errorf("dropfs: filename %q resolves to no file", name)
	}
	return safeComponent(name)
}

// SafePath reduces a peer-supplied relative path, such as "photos/2024/a.jpg",
// to one that is safe to create under a destination directory. The result is
// slash-separated; callers convert it with filepath.FromSlash.
//
// Both separator conventions split components, leading slashes are dropped
// (the name is always relative to the destination), and "." and empty
// components vanish. A ".." component is an error rather than something to
// strip: a sender naming one is either broken or probing, and flattening it
// would quietly put the file somewhere the sender did not say. Every
// remaining component goes through the same rules as SafeName.
func SafePath(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("dropfs: empty path")
	}
	if len(name) > MaxPathLen {
		return "", fmt.Errorf("dropfs: path is %d bytes, cap is %d", len(name), MaxPathLen)
	}
	if !utf8.ValidString(name) {
		return "", fmt.Errorf("dropfs: path is not valid UTF-8")
	}
	var parts []string
	for _, c := range strings.Split(strings.ReplaceAll(name, "\\", "/"), "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			return "", fmt.Errorf("dropfs: path %q climbs out of its directory", name)
		}
		if len(parts) == MaxPathDepth {
			return "", fmt.Errorf("dropfs: path %q is more than %d directories deep", name, MaxPathDepth)
		}
		sc, err := safeComponent(c)
		if err != nil {
			return "", fmt.Errorf("%w (in path %q)", err, name)
		}
		parts = append(parts, sc)
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("dropfs: path %q resolves to no file", name)
	}
	out := strings.Join(parts, "/")
	if len(out) > MaxPathLen {
		// The "_" prefixes can grow a path that was just under the cap.
		return "", fmt.Errorf("dropfs: path is %d bytes once made safe, cap is %d", len(out), MaxPathLen)
	}
	return out, nil
}

// safeComponent applies the per-component rules shared by SafeName and
// SafePath to one component that contains no separator.
//
// The Windows rules apply on every platform. The bytes are written here, but
// the files are often copied on to a Windows machine later, or written here
// onto an SMB share or an exFAT stick, and a name Windows reads differently
// from how it is written is a hazard wherever it is created.
func safeComponent(name string) (string, error) {
	// Bidirectional formatting characters reorder what follows them, so
	// "photo‮gpj.exe" displays as "photoexe.jpg" in a file manager.
	// Dropping them changes how a name renders, never what it refers to.
	name = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, name)

	for _, r := range name {
		if r == 0 || unicode.IsControl(r) {
			return "", fmt.Errorf("dropfs: filename contains a control character")
		}
	}

	// Characters Windows reserves in names. ':' matters most: NTFS reads
	// "a:b" as stream b of file a, which hides the bytes entirely.
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)

	// Windows silently drops trailing dots and spaces, so ".. " is ".." there
	// and "a.exe." is "a.exe". Trim them here so the name means one thing
	// everywhere, then judge what is left.
	name = strings.TrimRight(name, ". ")
	if name == "" {
		return "", fmt.Errorf("dropfs: filename resolves to no file")
	}

	if strings.HasPrefix(name, ".") || isReservedDevice(name) {
		// A leading dot is not a traversal risk, but writing hidden files
		// into someone's download directory is surprising. Make it visible.
		// A device name opens the device on Windows, whatever its extension,
		// instead of creating a file.
		name = "_" + name
	}
	if len(name) > MaxNameLen {
		return "", fmt.Errorf("dropfs: filename is %d bytes, cap is %d", len(name), MaxNameLen)
	}
	return name, nil
}

// isReservedDevice reports whether Windows reads name as a device: CON, PRN,
// AUX, NUL, COM1-9 or LPT1-9 (also with a superscript digit), CONIN$ or
// CONOUT$, in any case, with or without an extension.
func isReservedDevice(name string) bool {
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if rest, ok := strings.CutPrefix(stem, "COM"); ok {
		return isDeviceDigit(rest)
	}
	if rest, ok := strings.CutPrefix(stem, "LPT"); ok {
		return isDeviceDigit(rest)
	}
	return false
}

func isDeviceDigit(s string) bool {
	switch s {
	case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
		return true
	}
	return false
}
