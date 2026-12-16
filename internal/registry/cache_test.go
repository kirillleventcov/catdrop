package registry

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"testing"
	"time"
)

// docServer serves whatever document it currently holds, or an error
// status when it holds none.
type docServer struct {
	mu  sync.Mutex
	doc []byte
}

func (s *docServer) set(doc []byte) { s.mu.Lock(); s.doc = doc; s.mu.Unlock() }

func (s *docServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	doc := s.doc
	s.mu.Unlock()
	if doc == nil {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	w.Write(doc)
}

type cacheFixture struct {
	k     PrivateKey
	srv   *docServer
	hc    *http.Client
	ref   Ref
	cache *Cache
}

func newCacheFixture(t *testing.T) *cacheFixture {
	t.Helper()
	f := &cacheFixture{k: mustKey(t), srv: &docServer{}}
	s, hc := tlsServer(t, f.srv)
	f.hc = hc
	f.ref = refTo(t, s.URL+"/nodes.json", f.k)
	f.cache = &Cache{Dir: filepath.Join(t.TempDir(), "registry")}
	return f
}

// signed returns a document issued at issued and valid for validity.
func (f *cacheFixture) signed(t *testing.T, name string, issued time.Time, validity time.Duration) []byte {
	t.Helper()
	l := testList()
	l.Name = name
	l.Issued, l.Expires = issued, issued.Add(validity)
	return mustSign(t, l, f.k)
}

func (f *cacheFixture) update(t *testing.T, now time.Time) (*List, error) {
	t.Helper()
	return f.cache.Update(context.Background(), f.ref, f.hc, now)
}

const month = 30 * 24 * time.Hour

func TestCacheStoreAndLoad(t *testing.T) {
	f := newCacheFixture(t)
	if _, err := f.cache.Load(f.ref, tNow); !errors.Is(err, ErrNotCached) {
		t.Fatalf("empty cache: %v", err)
	}
	if !f.cache.Stale(f.ref, tNow, RefreshAfter) {
		t.Error("an empty cache is not stale")
	}

	doc := f.signed(t, "v1", tIssued, month)
	f.srv.set(doc)
	l, err := f.update(t, tNow)
	if err != nil || l.Name != "v1" {
		t.Fatalf("Update: %v, %v", l, err)
	}
	l, err = f.cache.Load(f.ref, tNow)
	if err != nil || l.Name != "v1" {
		t.Fatalf("Load: %v, %v", l, err)
	}

	// One file, named by a hex digest, holding the document verbatim, 0600
	// in a 0700 directory.
	entries, err := os.ReadDir(f.cache.Dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache dir: %v, %v", entries, err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}\.json$`).MatchString(entries[0].Name()) {
		t.Errorf("cache file name %q", entries[0].Name())
	}
	p := filepath.Join(f.cache.Dir, entries[0].Name())
	if b, _ := os.ReadFile(p); !bytes.Equal(b, doc) {
		t.Error("cached bytes differ from the document")
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
			t.Errorf("file mode %v", fi.Mode().Perm())
		}
		if fi, _ := os.Stat(f.cache.Dir); fi.Mode().Perm() != 0o700 {
			t.Errorf("dir mode %v", fi.Mode().Perm())
		}
	}

	// Age and Stale follow the time of the last store.
	stored := time.Now()
	if age, ok := f.cache.Age(f.ref, stored.Add(time.Hour)); !ok || age < 59*time.Minute || age > 61*time.Minute {
		t.Errorf("Age = %v, %v", age, ok)
	}
	if f.cache.Stale(f.ref, stored.Add(time.Hour), RefreshAfter) {
		t.Error("stale after an hour")
	}
	if !f.cache.Stale(f.ref, stored.Add(RefreshAfter+time.Minute), RefreshAfter) {
		t.Error("not stale after RefreshAfter")
	}

	// Another registry URL does not see this copy.
	other := f.ref
	other.URL += "?other"
	if _, err := f.cache.Load(other, tNow); !errors.Is(err, ErrNotCached) {
		t.Errorf("other ref: %v", err)
	}
	// Keys the copy is not signed by do not load it.
	stranger := f.ref
	stranger.Keys = []PublicKey{mustKey(t).Public()}
	if _, err := f.cache.Load(stranger, tNow); !errors.Is(err, ErrSignature) {
		t.Errorf("stranger key: %v", err)
	}
}

func TestCacheExpiry(t *testing.T) {
	f := newCacheFixture(t)
	f.srv.set(f.signed(t, "v1", tIssued, month))
	if _, err := f.update(t, tNow); err != nil {
		t.Fatal(err)
	}
	later := tIssued.Add(month + time.Second)
	if l, err := f.cache.Load(f.ref, later); !errors.Is(err, ErrExpired) || l != nil {
		t.Fatalf("Load after expiry: %v, %v", l, err)
	}

	// Registry down and the copy expired: nothing to use, and the error
	// says both.
	f.srv.set(nil)
	l, err := f.update(t, later)
	if l != nil || err == nil || !errors.Is(err, ErrExpired) {
		t.Fatalf("Update with expired copy and fetch failure: %v, %v", l, err)
	}
}

func TestCacheFallsBackWhenFetchFails(t *testing.T) {
	f := newCacheFixture(t)
	f.srv.set(f.signed(t, "v1", tIssued, month))
	if _, err := f.update(t, tNow); err != nil {
		t.Fatal(err)
	}

	t.Run("server down", func(t *testing.T) {
		f.srv.set(nil)
		l, err := f.update(t, tNow)
		if l == nil || l.Name != "v1" || err == nil {
			t.Fatalf("got %v, %v", l, err)
		}
	})
	t.Run("forged document", func(t *testing.T) {
		evil := testList()
		evil.Name = "evil"
		evil.Issued = tIssued.Add(time.Hour)
		f.srv.set(mustSign(t, evil, mustKey(t)))
		l, err := f.update(t, tNow)
		if l == nil || l.Name != "v1" || !errors.Is(err, ErrSignature) {
			t.Fatalf("got %v, %v", l, err)
		}
	})
	t.Run("expired document served", func(t *testing.T) {
		f.srv.set(f.signed(t, "v-stale", tIssued.Add(time.Hour), time.Hour))
		l, err := f.update(t, tNow)
		if l == nil || l.Name != "v1" || !errors.Is(err, ErrExpired) {
			t.Fatalf("got %v, %v", l, err)
		}
	})
	if l, err := f.cache.Load(f.ref, tNow); err != nil || l.Name != "v1" {
		t.Fatalf("the cached copy changed: %v, %v", l, err)
	}
}

func TestCacheRefusesRollback(t *testing.T) {
	f := newCacheFixture(t)
	old := f.signed(t, "old", tIssued, month)
	newer := f.signed(t, "new", tIssued.Add(24*time.Hour), month)

	f.srv.set(newer)
	if l, err := f.update(t, tNow); err != nil || l.Name != "new" {
		t.Fatalf("first update: %v, %v", l, err)
	}

	f.srv.set(old)
	l, err := f.update(t, tNow)
	if !errors.Is(err, ErrRollback) {
		t.Fatalf("rollback not refused: %v", err)
	}
	if l == nil || l.Name != "new" {
		t.Fatalf("rollback returned %v, want the cached list", l)
	}
	if l, err := f.cache.Load(f.ref, tNow); err != nil || l.Name != "new" {
		t.Fatalf("rollback overwrote the cache: %v, %v", l, err)
	}

	// The same Issued again (a re-signed or re-served copy) is fine.
	f.srv.set(newer)
	if l, err := f.update(t, tNow); err != nil || l.Name != "new" {
		t.Fatalf("same issued: %v, %v", l, err)
	}

	// A newer list replaces the cached one.
	f.srv.set(f.signed(t, "newest", tIssued.Add(48*time.Hour), month))
	if l, err := f.update(t, tNow); err != nil || l.Name != "newest" {
		t.Fatalf("newer: %v, %v", l, err)
	}
}

func TestCacheRefusesRollbackPastExpiredCopy(t *testing.T) {
	// The cached copy has expired, but an older list with a longer life must
	// still be refused: replaying it is exactly the attack.
	f := newCacheFixture(t)
	f.srv.set(f.signed(t, "short", tIssued.Add(48*time.Hour), 24*time.Hour))
	if _, err := f.update(t, tIssued.Add(50*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.srv.set(f.signed(t, "old-long", tIssued, month))
	l, err := f.update(t, tNow)
	if !errors.Is(err, ErrRollback) || l != nil {
		t.Fatalf("got %v, %v", l, err)
	}
}

func TestCacheReplacesCopyThatNoLongerVerifies(t *testing.T) {
	f := newCacheFixture(t)
	f.srv.set(f.signed(t, "v1", tIssued.Add(48*time.Hour), month))
	if _, err := f.update(t, tNow); err != nil {
		t.Fatal(err)
	}
	// Corrupt the stored copy: it must neither load nor act as a floor.
	entries, _ := os.ReadDir(f.cache.Dir)
	p := filepath.Join(f.cache.Dir, entries[0].Name())
	b, _ := os.ReadFile(p)
	b[len(b)/2] ^= 1
	os.WriteFile(p, b, 0o600)
	if _, err := f.cache.Load(f.ref, tNow); err == nil {
		t.Fatal("loaded a corrupted copy")
	}
	f.srv.set(f.signed(t, "older-but-only", tIssued, month))
	if l, err := f.update(t, tNow); err != nil || l.Name != "older-but-only" {
		t.Fatalf("got %v, %v", l, err)
	}
}

func TestNilCache(t *testing.T) {
	f := newCacheFixture(t)
	f.srv.set(f.signed(t, "v1", tIssued, month))
	for name, c := range map[string]*Cache{"nil": nil, "empty dir": {}} {
		t.Run(name, func(t *testing.T) {
			if _, err := c.Load(f.ref, tNow); !errors.Is(err, ErrNotCached) {
				t.Errorf("Load: %v", err)
			}
			if _, ok := c.Age(f.ref, tNow); ok {
				t.Error("Age reports a copy")
			}
			if !c.Stale(f.ref, tNow, RefreshAfter) {
				t.Error("not stale")
			}
			l, err := c.Update(context.Background(), f.ref, f.hc, tNow)
			if err != nil || l.Name != "v1" {
				t.Fatalf("Update: %v, %v", l, err)
			}
			if _, err := c.Load(f.ref, tNow); !errors.Is(err, ErrNotCached) {
				t.Errorf("Load after Update: %v", err)
			}
		})
	}
	if wd, _ := os.Getwd(); wd != "" {
		if m, _ := filepath.Glob(filepath.Join(wd, "*.json")); len(m) > 0 {
			t.Errorf("an empty-Dir cache wrote into the working directory: %v", m)
		}
	}
}

func TestCacheStoreFailureStillReturnsList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on a file standing where the directory should be")
	}
	f := newCacheFixture(t)
	if err := os.WriteFile(f.cache.Dir, []byte("in the way"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.srv.set(f.signed(t, "v1", tIssued, month))
	l, err := f.update(t, tNow)
	if l == nil || l.Name != "v1" || err == nil {
		t.Fatalf("got %v, %v", l, err)
	}
}
