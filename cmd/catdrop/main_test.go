package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kirillleventcov/catdrop/internal/invite"
)

// singleUseBroker serves one sealed invitation once, then answers 404 as the
// real broker does for a link whose last use is spent.
type singleUseBroker struct {
	mu      sync.Mutex
	sealed  []byte
	fetches int
}

func (b *singleUseBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/api/i/") {
		http.NotFound(w, r)
		return
	}
	b.fetches++
	if b.sealed == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(invite.GetResponse{
		Ciphertext:    base64.RawURLEncoding.EncodeToString(b.sealed),
		UsesRemaining: 0,
	})
	b.sealed = nil
}

func (b *singleUseBroker) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fetches
}

// TestResolveReopensUsedUpLink: a single-use link is spent by the first
// fetch, so before the cache a second 'catdrop get <link>' (the only way to
// resume an interrupted download, or to retry after a failed connect) hit a
// 404. It must reopen from the copy kept on this machine, without spending
// anything at the broker, until the transfer is done.
func TestResolveReopensUsedUpLink(t *testing.T) {
	k, _ := invite.NewKey()
	secret, _ := invite.NewSecret()
	want := &invite.Payload{Token: "the-token", SessionSecret: invite.EncodeSecret(secret), Port: 8080}
	sealed, err := invite.Seal(k, want)
	if err != nil {
		t.Fatal(err)
	}
	broker := &singleUseBroker{sealed: sealed}
	srv := httptest.NewServer(broker)
	defer srv.Close()
	link, err := invite.URL(srv.URL, "abcdefgh", k)
	if err != nil {
		t.Fatal(err)
	}
	cache := &invite.Cache{Dir: t.TempDir()}

	p1, done, err := resolve(link, nil, cache)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if p1.Token != want.Token {
		t.Fatalf("first open gave token %q, want %q", p1.Token, want.Token)
	}

	// The interrupted run is gone; the user runs the same command again.
	p2, _, err := resolve(link, nil, cache)
	if err != nil {
		t.Fatalf("reopening a used-up link: %v", err)
	}
	if p2.Token != want.Token || p2.SessionSecret != want.SessionSecret {
		t.Error("the reopened invitation differs from the one first opened")
	}
	if n := broker.count(); n != 1 {
		t.Errorf("the broker was asked %d times, want 1: reopening must not spend a use", n)
	}

	// Once the transfer completes, the copy goes, and the link is as spent
	// here as it is at the broker.
	done()
	if _, _, err := resolve(link, nil, cache); err == nil {
		t.Error("the link still opened after the transfer finished and its copy was dropped")
	}
}

// TestResolveWithoutCacheSpendsTheLink pins the behaviour --ephemeral asks
// for: nothing is kept, so a used-up link stays used up.
func TestResolveWithoutCacheSpendsTheLink(t *testing.T) {
	k, _ := invite.NewKey()
	secret, _ := invite.NewSecret()
	sealed, _ := invite.Seal(k, &invite.Payload{Token: "t", SessionSecret: invite.EncodeSecret(secret), Port: 1})
	srv := httptest.NewServer(&singleUseBroker{sealed: sealed})
	defer srv.Close()
	link, _ := invite.URL(srv.URL, "abcdefgh", k)

	if _, _, err := resolve(link, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolve(link, nil, nil); err == nil {
		t.Error("a used-up link opened again with no cache")
	}
}
