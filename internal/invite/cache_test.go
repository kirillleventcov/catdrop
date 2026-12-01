package invite

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCacheRoundTrip(t *testing.T) {
	c := &Cache{Dir: filepath.Join(t.TempDir(), "invitations")}
	const base, id = "https://catdrop.example", "abc123"

	if _, ok := c.Load(base, id); ok {
		t.Fatal("an empty cache returned an invitation")
	}
	if err := c.Store(base, id, []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	got, ok := c.Load(base, id)
	if !ok || string(got) != "sealed" {
		t.Fatalf("Load = %q, %v; want the stored bytes", got, ok)
	}
	if _, ok := c.Load(base, "other"); ok {
		t.Error("a different id returned the stored invitation")
	}
	if _, ok := c.Load("https://elsewhere.example", id); ok {
		t.Error("the same id at a different broker returned the stored invitation")
	}

	di, err := os.Stat(c.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("cache directory mode is %o, want 700", perm)
	}
	fi, err := os.Stat(c.path(base, id))
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("cache file mode is %o, want 600", perm)
	}

	c.Forget(base, id)
	if _, ok := c.Load(base, id); ok {
		t.Error("a forgotten invitation was still returned")
	}
}

// TestCacheHoldsOnlyCiphertext: what reaches the disk is what the broker
// held, which nothing but the link's key opens.
func TestCacheHoldsOnlyCiphertext(t *testing.T) {
	c := &Cache{Dir: t.TempDir()}
	k, _ := NewKey()
	secret, _ := NewSecret()
	p := &Payload{Token: "tok-tok-tok-plaintext", SessionSecret: EncodeSecret(secret), Port: 8080, Hint: "a hint"}
	sealed, err := Seal(k, p)
	if err != nil {
		t.Fatal(err)
	}
	const base, id = "https://b.example", "invitation-id-1234"
	if err := c.Store(base, id, sealed); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(c.path(base, id))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{p.Token, p.SessionSecret, p.Hint, id, "b.example"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("the cache file contains %q in the clear", s)
		}
	}
	names, _ := os.ReadDir(c.Dir)
	for _, n := range names {
		if bytes.Contains([]byte(n.Name()), []byte("b.example")) || bytes.Contains([]byte(n.Name()), []byte(id)) {
			t.Errorf("the cache file name %q gives away the broker or the id", n.Name())
		}
	}

	other, _ := NewKey()
	if _, err := Open(other, raw); err == nil {
		t.Error("the cached copy opened under a key other than the link's")
	}
	if got, err := Open(k, raw); err != nil || got.Token != p.Token {
		t.Errorf("the cached copy did not open under the link's key: %v", err)
	}
}

func TestCachePrune(t *testing.T) {
	c := &Cache{Dir: t.TempDir()}
	c.Store("b", "old", []byte("x"))
	c.Store("b", "new", []byte("y"))
	stray := filepath.Join(c.Dir, cacheTmpPrefix+"leftover")
	os.WriteFile(stray, []byte("z"), 0o600)
	unrelated := filepath.Join(c.Dir, "not-ours.txt")
	os.WriteFile(unrelated, []byte("keep me"), 0o600)

	long := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{c.path("b", "old"), stray, unrelated} {
		if err := os.Chtimes(p, long, long); err != nil {
			t.Fatal(err)
		}
	}

	c.Prune(24 * time.Hour)
	if _, ok := c.Load("b", "old"); ok {
		t.Error("an invitation older than maxAge survived Prune")
	}
	if _, ok := c.Load("b", "new"); !ok {
		t.Error("a recent invitation was pruned")
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Error("an old temporary file survived Prune")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Error("Prune removed a file it did not create")
	}
}

func TestNilCacheKeepsNothing(t *testing.T) {
	var c *Cache
	if err := c.Store("b", "id", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Load("b", "id"); ok {
		t.Error("a nil cache returned an invitation")
	}
	c.Forget("b", "id")
	c.Prune(time.Hour)
}
