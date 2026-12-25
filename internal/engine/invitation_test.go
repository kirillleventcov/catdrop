//go:build !js

package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
// fetch, so before the cache a second opening of the link (the only way to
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

	p1, done, err := resolve(context.Background(), link, nil, cache, newEmitter(nil))
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	if p1.Token != want.Token {
		t.Fatalf("first open gave token %q, want %q", p1.Token, want.Token)
	}

	// The interrupted run is gone; the user runs the same command again.
	p2, _, err := resolve(context.Background(), link, nil, cache, newEmitter(nil))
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
	if _, _, err := resolve(context.Background(), link, nil, cache, newEmitter(nil)); err == nil {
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

	if _, _, err := resolve(context.Background(), link, nil, nil, newEmitter(nil)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolve(context.Background(), link, nil, nil, newEmitter(nil)); err == nil {
		t.Error("a used-up link opened again with no cache")
	}
}

// TestPublishForms pins what a sender hands out: a bare string with no
// broker, a counted short link for a bounded number of recipients, and the
// whole invitation as a page address when anyone may open it.
func TestPublishForms(t *testing.T) {
	secret, _ := invite.NewSecret()
	payload := &invite.Payload{Token: "the-token", SessionSecret: invite.EncodeSecret(secret), Port: 8080}

	var stored struct {
		mu      sync.Mutex
		maxUses int
		deleted bool
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stored.mu.Lock()
		defer stored.mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			var req invite.PutRequest
			json.NewDecoder(r.Body).Decode(&req)
			stored.maxUses = req.MaxUses
			json.NewEncoder(w).Encode(invite.PutResponse{ID: "abcdefgh", DeleteToken: "del"})
		case http.MethodDelete:
			stored.deleted = r.Header.Get("Authorization") == "Bearer del"
			w.Write([]byte(`{"deleted":true}`))
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	direct, err := publish(ctx, publishOptions{payload: payload, recipients: 1})
	if err != nil {
		t.Fatal(err)
	}
	if direct.kind != "direct" || !invite.IsDirect(direct.text) || direct.cancel != nil {
		t.Errorf("with no broker: %+v", direct)
	}

	link, err := publish(ctx, publishOptions{payload: payload, broker: srv.URL, ttl: 3600e9, recipients: 3})
	if err != nil {
		t.Fatal(err)
	}
	if link.kind != "link" || !strings.HasPrefix(link.text, srv.URL+"/i/abcdefgh#") {
		t.Errorf("with a broker: %+v", link)
	}
	if stored.maxUses != 3 {
		t.Errorf("the broker was told %d uses, want one per recipient (3)", stored.maxUses)
	}
	if linkBase(link.text) != srv.URL {
		t.Errorf("linkBase(%q) = %q", link.text, linkBase(link.text))
	}
	link.cancel()
	if !stored.deleted {
		t.Error("cancel did not delete the stored invitation")
	}

	open, err := publish(ctx, publishOptions{payload: payload, broker: srv.URL, recipients: 0, em: newEmitter(nil)})
	if err != nil {
		t.Fatal(err)
	}
	inner, ok := directFromText(open.text)
	if open.kind != "direct" || !ok || !strings.HasPrefix(open.text, srv.URL+"/#") {
		t.Fatalf("for anyone: %+v", open)
	}
	if linkBase(open.text) != "" {
		t.Error("a page address carrying a whole invitation was taken for a broker link")
	}
	got, _, err := resolve(ctx, open.text, nil, nil, newEmitter(nil))
	if err != nil || got.Token != payload.Token {
		t.Errorf("opening it: %v, %+v", err, got)
	}
	if p, err := invite.DecodeDirect(inner); err != nil || p.Token != payload.Token {
		t.Errorf("the string after '#': %v", err)
	}
}

// TestPublishOutlivingTheBroker: a broker that keeps a link for less time
// than the invitation lasts would leave the sender promising something that
// no longer opens. The whole invitation is handed out instead, and what was
// stored is taken back.
func TestPublishOutlivingTheBroker(t *testing.T) {
	secret, _ := invite.NewSecret()
	payload := &invite.Payload{Token: "the-token", SessionSecret: invite.EncodeSecret(secret), Port: 8080}
	for _, tc := range []struct {
		name    string
		granted int // what the broker says it keeps, in seconds; 0 for one that does not say
		ttl     time.Duration
		kind    string
	}{
		{"granted in full", 3600, time.Hour, "link"},
		{"cut short", 3600, 2 * time.Hour, "direct"},
		{"a fraction of a second over", 3600, time.Hour + 300*time.Millisecond, "link"},
		{"an older broker, within the usual cap", 0, 24 * time.Hour, "link"},
		{"an older broker, over the usual cap", 0, 7 * 24 * time.Hour, "direct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deleted atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deleted.Store(true)
					return
				}
				json.NewEncoder(w).Encode(invite.PutResponse{ID: "abcdefgh", DeleteToken: "del", TTLSeconds: tc.granted})
			}))
			defer srv.Close()

			var said []string
			em := newEmitter(func(ev Event) {
				if ev.Event == EvLog {
					said = append(said, ev.Message)
				}
			})
			pub, err := publish(context.Background(), publishOptions{
				payload: payload, broker: srv.URL, ttl: tc.ttl, recipients: 1, em: em,
			})
			if err != nil {
				t.Fatal(err)
			}
			if pub.kind != tc.kind {
				t.Fatalf("handed out %s %q, want a %s", pub.kind, pub.text, tc.kind)
			}
			if direct := tc.kind == "direct"; deleted.Load() != direct || (len(said) == 1) != direct {
				t.Errorf("deleted at the broker: %v, told the sender: %q", deleted.Load(), said)
			}
		})
	}
}
