package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

var (
	// ErrNotCached means the cache holds no copy for the registry.
	ErrNotCached = errors.New("registry: no cached copy of the node list")

	// ErrRollback means a fetched list was issued before the one already
	// cached. Whoever serves the file is replaying an old list, perhaps one
	// that still names nodes the registry has since removed.
	ErrRollback = errors.New("registry: refusing a node list older than the cached one")
)

// Cache keeps the last verified document of each registry on disk, so a
// client can start without fetching and can refuse a list older than one it
// has already seen.
//
// It stores the signed document, not the parsed list, and verifies it again
// on every load, so a file planted in Dir is worth nothing without the
// registry's key.
//
// A nil *Cache, or one with an empty Dir, keeps nothing, and every method
// is safe to call on it.
type Cache struct {
	// Dir holds one file per registry URL. Update creates it, mode 0700.
	Dir string
}

const (
	cacheSuffix    = ".json"
	cacheTmpPrefix = ".tmp-"
)

// path files a registry under a digest of its URL. The keys are left out on
// purpose: a client that adds a registry's new key to its Ref keeps its
// rollback floor, as long as the stored copy still verifies.
func (c *Cache) path(ref Ref) string {
	sum := sha256.Sum256([]byte("catdrop registry cache v1\x00" + ref.URL))
	return filepath.Join(c.Dir, hex.EncodeToString(sum[:])+cacheSuffix)
}

func (c *Cache) off() bool { return c == nil || c.Dir == "" }

func (c *Cache) read(ref Ref) ([]byte, error) {
	if c.off() {
		return nil, ErrNotCached
	}
	b, err := readFile(c.path(ref))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotCached
	}
	return b, err
}

// Load returns the cached list for ref if it verifies under ref's keys and
// is current at now. It returns ErrNotCached if there is no copy, and
// ErrExpired (wrapped) if the copy has expired.
func (c *Cache) Load(ref Ref, now time.Time) (*List, error) {
	b, err := c.read(ref)
	if err != nil {
		return nil, err
	}
	l, err := Verify(b, ref.Keys, now)
	if err != nil {
		return nil, fmt.Errorf("%w (the cached copy)", err)
	}
	return l, nil
}

// Age returns how long ago the copy for ref was last stored, that is, last
// fetched successfully. ok is false if there is no copy.
func (c *Cache) Age(ref Ref, now time.Time) (age time.Duration, ok bool) {
	if c.off() {
		return 0, false
	}
	fi, err := os.Stat(c.path(ref))
	if err != nil {
		return 0, false
	}
	return now.Sub(fi.ModTime()), true
}

// Stale reports whether the copy for ref is missing or was stored more than
// maxAge before now, so the caller should call Update rather than Load.
// RefreshAfter is the suggested maxAge.
func (c *Cache) Stale(ref Ref, now time.Time, maxAge time.Duration) bool {
	age, ok := c.Age(ref, now)
	return !ok || age > maxAge
}

// Update fetches ref's document through hc (see Fetch), verifies it at now,
// refuses it if it was issued before the cached copy, and stores it.
//
// The results read as follows:
//
//   - a list and a nil error: the fresh list, now cached;
//   - a list and an error: the list is usable, and the error is a warning
//     to show. Either the fetch, the verification or the rollback check
//     failed and the list is the still-valid cached copy, or the fresh list
//     could not be stored;
//   - nil and an error: there is no list to use.
//
// The rollback check uses the cached copy even after it has expired, since
// an attacker replaying an old document is the case it exists for. It
// cannot use a copy that no longer verifies under ref's keys; such a copy is
// replaced.
func (c *Cache) Update(ctx context.Context, ref Ref, hc *http.Client, now time.Time) (*List, error) {
	var cached *List
	var cacheErr error
	var floor time.Time
	if old, err := c.read(ref); err != nil {
		cacheErr = err
	} else if ol, err := verifySignature(old, ref.Keys); err != nil {
		cacheErr = fmt.Errorf("%w (the cached copy)", err)
	} else {
		floor = ol.Issued
		if err := checkTime(ol, now); err != nil {
			cacheErr = fmt.Errorf("%w (the cached copy)", err)
		} else {
			cached = ol
		}
	}

	doc, err := Fetch(ctx, ref, hc)
	var l *List
	if err == nil {
		l, err = Verify(doc, ref.Keys, now)
	}
	if err == nil && l.Issued.Before(floor) {
		err = fmt.Errorf("%w: fetched list was issued at %s, the cached one at %s", ErrRollback,
			l.Issued.UTC().Format(time.RFC3339), floor.UTC().Format(time.RFC3339))
	}
	if err != nil {
		if cached != nil {
			return cached, err
		}
		if cacheErr != nil && !errors.Is(cacheErr, ErrNotCached) {
			err = errors.Join(err, cacheErr)
		}
		return nil, err
	}
	if err := c.store(ref, doc); err != nil {
		return l, err
	}
	return l, nil
}

// store writes doc for ref through a temporary file and a rename, so a
// crash leaves the old copy or the new one, never a torn one.
func (c *Cache) store(ref Ref, doc []byte) error {
	if c.off() {
		return nil
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return fmt.Errorf("registry: caching the node list: %w", err)
	}
	f, err := os.CreateTemp(c.Dir, cacheTmpPrefix+"*") // mode 0600
	if err != nil {
		return fmt.Errorf("registry: caching the node list: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op once the rename succeeds
	if _, err := f.Write(doc); err != nil {
		f.Close()
		return fmt.Errorf("registry: caching the node list: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("registry: caching the node list: %w", err)
	}
	if err := os.Rename(tmp, c.path(ref)); err != nil {
		return fmt.Errorf("registry: caching the node list: %w", err)
	}
	return nil
}
