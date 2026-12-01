package invite

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Cache keeps the sealed invitations this machine has fetched from a broker,
// so that a link whose last use is spent can still be reopened here.
//
// Without it a single-use link is gone the moment it is first opened, and a
// transfer interrupted after that can never be resumed: the token it needs
// was only ever held in the memory of the process that died.
//
// What it keeps is the ciphertext exactly as the broker stored it, filed
// under a digest of the broker and the id. The key that opens it lives only
// in the link, so a copy read off this disk is worth what the broker's own
// row is worth to someone who reads the broker: nothing without the link.
//
// A nil *Cache keeps nothing, and every method is safe to call on it.
type Cache struct {
	// Dir holds one file per invitation. Store creates it.
	Dir string
}

const (
	cacheSuffix    = ".sealed"
	cacheTmpPrefix = ".tmp-"
)

func (c *Cache) path(base, id string) string {
	sum := sha256.Sum256([]byte(base + "\x00" + id))
	return filepath.Join(c.Dir, hex.EncodeToString(sum[:])+cacheSuffix)
}

// Load returns the sealed invitation stored for base and id, if any.
func (c *Cache) Load(base, id string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	b, err := os.ReadFile(c.path(base, id))
	if err != nil || len(b) == 0 || len(b) > MaxCiphertext {
		return nil, false
	}
	return b, true
}

// Store saves a sealed invitation for base and id.
//
// It writes a temporary file and renames it into place, so a crash leaves
// the old copy or the new one, never a torn one.
func (c *Cache) Store(base, id string, sealed []byte) error {
	if c == nil {
		return nil
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return fmt.Errorf("invite: %w", err)
	}
	f, err := os.CreateTemp(c.Dir, cacheTmpPrefix+"*")
	if err != nil {
		return fmt.Errorf("invite: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op once the rename succeeds
	if _, err := f.Write(sealed); err != nil {
		f.Close()
		return fmt.Errorf("invite: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("invite: %w", err)
	}
	if err := os.Rename(tmp, c.path(base, id)); err != nil {
		return fmt.Errorf("invite: %w", err)
	}
	return nil
}

// Forget removes the copy stored for base and id, if there is one.
func (c *Cache) Forget(base, id string) {
	if c == nil {
		return
	}
	os.Remove(c.path(base, id))
}

// Prune removes copies stored more than maxAge ago, along with temporary
// files a crash left behind. It touches nothing else in Dir.
//
// A copy is only useful while its sender is still running, so an old one is
// dead weight, and a record that this machine opened an invitation then.
func (c *Cache) Prune(maxAge time.Duration) {
	if c == nil {
		return
	}
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, cacheSuffix) && !strings.HasPrefix(name, cacheTmpPrefix) {
			continue
		}
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if fi.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(c.Dir, name))
		}
	}
}
