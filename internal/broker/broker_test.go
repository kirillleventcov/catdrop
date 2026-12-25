package broker

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These port worker/test/broker.test.ts case by case, under the same names
// where a case carries over, followed by what the in-memory store adds.

// clock is a settable time source.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTest(t *testing.T, cfg Config) (*Broker, *clock) {
	t.Helper()
	clk := &clock{now: time.Unix(1_800_000_000, 0)}
	if cfg.Now == nil {
		cfg.Now = clk.Now
	}
	if cfg.JanitorInterval == 0 {
		cfg.JanitorInterval = -1
	}
	b := New(cfg)
	t.Cleanup(func() { b.Close() })
	return b, clk
}

var ciphertext = b64urlEncode([]byte{1, 2, 3, 4, 5})

func do(b *Broker, method, path string, body []byte, hdr map[string]string) *httptest.ResponseRecorder {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req := httptest.NewRequest(method, "https://catdrop.example"+path, r)
	req.RemoteAddr = "203.0.113.1:4000"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	b.ServeHTTP(w, req)
	return w
}

func postFrom(b *Broker, body any, ip string) *httptest.ResponseRecorder {
	j, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "https://catdrop.example/api/i", bytes.NewReader(j))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":4000"
	w := httptest.NewRecorder()
	b.ServeHTTP(w, req)
	return w
}

func post(b *Broker, body any) *httptest.ResponseRecorder { return postFrom(b, body, "203.0.113.1") }

type stored struct {
	ID          string `json:"id"`
	DeleteToken string `json:"delete_token"`
	TTL         int64  `json:"ttl"`
}

func store(t *testing.T, b *Broker, overrides map[string]any) stored {
	t.Helper()
	body := map[string]any{"c": ciphertext, "ttl": 3600, "max_uses": 1}
	for k, v := range overrides {
		body[k] = v
	}
	w := post(b, body)
	if w.Code != http.StatusOK {
		t.Fatalf("POST: %d %s", w.Code, w.Body)
	}
	var s stored
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func get(b *Broker, id string) *httptest.ResponseRecorder {
	return do(b, http.MethodGet, "/api/i/"+id, nil, nil)
}

func del(b *Broker, id, token string) *httptest.ResponseRecorder {
	hdr := map[string]string{}
	if token != "" {
		hdr["Authorization"] = "Bearer " + token
	}
	return do(b, http.MethodDelete, "/api/i/"+id, nil, hdr)
}

// POST /api/i

func TestStoresAndReturnsIDAndDeleteToken(t *testing.T) {
	b, _ := newTest(t, Config{})
	s := store(t, b, nil)
	// 128 bits of entropy, base64url, unpadded.
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`).MatchString(s.ID) {
		t.Errorf("id %q", s.ID)
	}
	if len(s.DeleteToken) < 43 {
		t.Errorf("delete token %q is short", s.DeleteToken)
	}
}

func TestIDsAreUnpredictable(t *testing.T) {
	b, _ := newTest(t, Config{})
	ids := map[string]bool{}
	for range 20 {
		ids[store(t, b, nil).ID] = true
	}
	if len(ids) != 20 {
		t.Errorf("%d distinct ids out of 20", len(ids))
	}
}

func TestRejectsBodyOverCap(t *testing.T) {
	b, _ := newTest(t, Config{})
	if w := post(b, map[string]any{"c": b64urlEncode(make([]byte, 9000))}); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("got %d, want 413", w.Code)
	}
	// A declared length over the cap is refused before reading.
	req := httptest.NewRequest(http.MethodPost, "/api/i", strings.NewReader("{}"))
	req.ContentLength = MaxBody + 1
	w := httptest.NewRecorder()
	b.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("declared length: got %d, want 413", w.Code)
	}
}

func TestRejectsCiphertextOverCap(t *testing.T) {
	b, _ := newTest(t, Config{})
	w := post(b, map[string]any{"c": b64urlEncode(make([]byte, 5000))})
	if w.Code != http.StatusBadRequest && w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("got %d, want 400 or 413", w.Code)
	}
	if w := post(b, map[string]any{"c": b64urlEncode(make([]byte, MaxCiphertext))}); w.Code != http.StatusOK {
		t.Errorf("exactly the cap: got %d", w.Code)
	}
	if w := post(b, map[string]any{"c": ""}); w.Code != http.StatusBadRequest {
		t.Errorf("empty ciphertext: got %d", w.Code)
	}
}

func TestRejectsMalformedJSONAndMissingCiphertext(t *testing.T) {
	b, _ := newTest(t, Config{})
	for _, body := range []string{"{not json", "", `{"c":`} {
		if w := do(b, http.MethodPost, "/api/i", []byte(body), nil); w.Code != http.StatusBadRequest {
			t.Errorf("%q: got %d, want 400", body, w.Code)
		}
	}
	for _, body := range []any{map[string]any{"ttl": 60}, map[string]any{"c": 5}, []int{1}, "c", nil} {
		if w := post(b, body); w.Code != http.StatusBadRequest {
			t.Errorf("%v: got %d, want 400", body, w.Code)
		}
	}
	if w := post(b, map[string]any{"c": "not*base64"}); w.Code != http.StatusBadRequest {
		t.Errorf("bad base64: got %d", w.Code)
	}
	if b.Len() != 0 {
		t.Errorf("%d invitations stored from bad requests", b.Len())
	}
}

func TestClampsOverlongTTL(t *testing.T) {
	b, clk := newTest(t, Config{})
	s := store(t, b, map[string]any{"ttl": 999999999})
	if got := b.invites[s.ID].expires; got.After(clk.Now().Add(DefaultMaxTTL)) {
		t.Errorf("expires %v after now, want at most %v", got.Sub(clk.Now()), DefaultMaxTTL)
	}
}

func TestTTLClamping(t *testing.T) {
	b, clk := newTest(t, Config{MaxTTL: 2 * time.Hour})
	for _, tc := range []struct {
		ttl  any
		want time.Duration
	}{
		{1, MinTTL},
		{-5, MinTTL},
		{nil, MinTTL}, // Number(null) is 0
		{"120", 2 * time.Minute},
		{120.9, 2 * time.Minute},
		{"soon", DefaultTTL},
		{map[string]any{}, DefaultTTL},
		{1e300, 2 * time.Hour},
	} {
		s := store(t, b, map[string]any{"ttl": tc.ttl})
		if got := b.invites[s.ID].expires.Sub(clk.Now()); got != tc.want {
			t.Errorf("ttl %v: lives %v, want %v", tc.ttl, got, tc.want)
		}
		if got := time.Duration(s.TTL) * time.Second; got != tc.want {
			t.Errorf("ttl %v: the reply grants %v, want %v", tc.ttl, got, tc.want)
		}
	}
	w := post(b, map[string]any{"c": ciphertext})
	var got stored
	json.Unmarshal(w.Body.Bytes(), &got)
	if d := b.invites[got.ID].expires.Sub(clk.Now()); d != DefaultTTL {
		t.Errorf("no ttl: lives %v, want %v", d, DefaultTTL)
	}

	// A maximum under the default bounds the default as well.
	short, clk2 := newTest(t, Config{MaxTTL: 10 * time.Minute})
	w = post(short, map[string]any{"c": ciphertext})
	json.Unmarshal(w.Body.Bytes(), &got)
	if d := short.invites[got.ID].expires.Sub(clk2.Now()); d != 10*time.Minute {
		t.Errorf("no ttl under a 10m maximum: lives %v", d)
	}
}

func TestMaxUsesClamping(t *testing.T) {
	b, _ := newTest(t, Config{})
	for _, tc := range []struct {
		uses any
		want int
	}{{0, 1}, {-3, 1}, {1, 1}, {7, 7}, {101, 100}, {1e9, 100}, {"x", 1}, {true, 1}} {
		s := store(t, b, map[string]any{"max_uses": tc.uses})
		if got := b.invites[s.ID].usesRemaining; got != tc.want {
			t.Errorf("max_uses %v: %d uses, want %d", tc.uses, got, tc.want)
		}
	}
}

func TestRateLimitsBySourceWithoutStoringIt(t *testing.T) {
	b, _ := newTest(t, Config{})
	const ip = "198.51.100.7"
	limited := false
	for range 25 {
		if postFrom(b, map[string]any{"c": ciphertext}, ip).Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("25 posts from one source were never limited")
	}
	// Whatever the counters hold, it must not be the address itself.
	if len(b.counters) == 0 {
		t.Fatal("no counters")
	}
	hexKey := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for k := range b.counters {
		if strings.Contains(k, ip) || !hexKey.MatchString(k) {
			t.Errorf("counter key %q", k)
		}
	}
}

func TestOtherSourceNotLimited(t *testing.T) {
	b, _ := newTest(t, Config{})
	for range 21 {
		postFrom(b, map[string]any{"c": ciphertext}, "198.51.100.8")
	}
	if w := postFrom(b, map[string]any{"c": ciphertext}, "198.51.100.9"); w.Code != http.StatusOK {
		t.Errorf("another source: got %d", w.Code)
	}
}

// TestRateLimitWindow checks the window is fixed: the 21st post is refused,
// and the next window starts fresh.
func TestRateLimitWindow(t *testing.T) {
	b, clk := newTest(t, Config{RateLimit: 3, RateWindow: time.Minute})
	// Start at a window boundary so the arithmetic is plain.
	clk.Advance(time.Duration(60-clk.Now().Unix()%60) * time.Second)
	for i := range 3 {
		if w := post(b, map[string]any{"c": ciphertext}); w.Code != http.StatusOK {
			t.Fatalf("post %d: %d", i, w.Code)
		}
	}
	if w := post(b, map[string]any{"c": ciphertext}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("post over the limit: %d", w.Code)
	}
	clk.Advance(59 * time.Second)
	if w := post(b, map[string]any{"c": ciphertext}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("same window: %d", w.Code)
	}
	clk.Advance(time.Second)
	if w := post(b, map[string]any{"c": ciphertext}); w.Code != http.StatusOK {
		t.Fatalf("next window: %d", w.Code)
	}
	// The old window's counter expires and is purged.
	b.Purge()
	if len(b.counters) != 1 {
		t.Errorf("%d counters after purging, want the current window's alone", len(b.counters))
	}
}

// TestRateLimitIPv6Prefix counts a /64 as one source, and an IPv4-mapped
// address as its IPv4 form.
func TestRateLimitIPv6Prefix(t *testing.T) {
	b, _ := newTest(t, Config{RateLimit: 2})
	for i, ip := range []string{"[2001:db8:1:2::1]", "[2001:db8:1:2:ffff::9]"} {
		if w := postFrom(b, map[string]any{"c": ciphertext}, ip); w.Code != http.StatusOK {
			t.Fatalf("post %d: %d", i, w.Code)
		}
	}
	if w := postFrom(b, map[string]any{"c": ciphertext}, "[2001:db8:1:2::77]"); w.Code != http.StatusTooManyRequests {
		t.Errorf("a third address in the same /64: %d, want 429", w.Code)
	}
	if w := postFrom(b, map[string]any{"c": ciphertext}, "[2001:db8:1:3::1]"); w.Code != http.StatusOK {
		t.Errorf("another /64: %d", w.Code)
	}
	for i, ip := range []string{"192.0.2.5", "[::ffff:192.0.2.5]"} {
		if w := postFrom(b, map[string]any{"c": ciphertext}, ip); w.Code != http.StatusOK {
			t.Fatalf("v4 post %d: %d", i, w.Code)
		}
	}
	if w := postFrom(b, map[string]any{"c": ciphertext}, "192.0.2.5"); w.Code != http.StatusTooManyRequests {
		t.Errorf("the mapped address counted apart from its IPv4 form: %d", w.Code)
	}
}

// TestClientIPHeader trusts a proxy's header only when told to.
func TestClientIPHeader(t *testing.T) {
	postVia := func(b *Broker, xff string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/i", strings.NewReader(`{"c":"`+ciphertext+`"}`))
		req.RemoteAddr = "10.0.0.1:5000" // the proxy
		req.Header.Set("X-Forwarded-For", xff)
		w := httptest.NewRecorder()
		b.ServeHTTP(w, req)
		return w.Code
	}

	// By default the header is ignored: everyone behind it is the proxy.
	plain, _ := newTest(t, Config{RateLimit: 1})
	if postVia(plain, "198.51.100.1") != http.StatusOK || postVia(plain, "198.51.100.2") != http.StatusTooManyRequests {
		t.Error("the header was honoured without ClientIPHeader")
	}

	trusting, _ := newTest(t, Config{RateLimit: 1, ClientIPHeader: "X-Forwarded-For"})
	if postVia(trusting, "198.51.100.1") != http.StatusOK || postVia(trusting, "198.51.100.2") != http.StatusOK {
		t.Error("two clients behind a trusted proxy shared a counter")
	}
	// The last entry is the one the proxy added; earlier ones are the
	// client's own claims.
	if postVia(trusting, "203.0.113.50, 198.51.100.1") != http.StatusTooManyRequests {
		t.Error("a forged leading entry escaped the limit")
	}
}

// GET /api/i/{id}

func TestReturnsExactCiphertext(t *testing.T) {
	b, _ := newTest(t, Config{})
	s := store(t, b, nil)
	w := get(b, s.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("GET: %d", w.Code)
	}
	var body struct {
		C             string `json:"c"`
		UsesRemaining int    `json:"uses_remaining"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	c, err := b64urlDecode(body.C)
	if err != nil || !bytes.Equal(c, []byte{1, 2, 3, 4, 5}) || body.UsesRemaining != 0 {
		t.Errorf("got %v (%v), %d uses left", c, err, body.UsesRemaining)
	}
}

func TestBurnsSingleUse(t *testing.T) {
	b, _ := newTest(t, Config{})
	s := store(t, b, map[string]any{"max_uses": 1})
	if w := get(b, s.ID); w.Code != http.StatusOK {
		t.Fatalf("first GET: %d", w.Code)
	}
	if w := get(b, s.ID); w.Code != http.StatusNotFound {
		t.Errorf("second GET: %d, want 404", w.Code)
	}
	if _, ok := b.invites[s.ID]; ok {
		t.Error("a consumed invitation is still stored")
	}
}

func TestHonoursMaxUsesAboveOne(t *testing.T) {
	b, _ := newTest(t, Config{})
	s := store(t, b, map[string]any{"max_uses": 3})
	for i := range 3 {
		if w := get(b, s.ID); w.Code != http.StatusOK {
			t.Fatalf("GET %d: %d", i, w.Code)
		}
	}
	if w := get(b, s.ID); w.Code != http.StatusNotFound {
		t.Errorf("fourth GET: %d, want 404", w.Code)
	}
}

func TestNoExpiredBeforeCleanup(t *testing.T) {
	b, clk := newTest(t, Config{})
	s := store(t, b, map[string]any{"ttl": 60})
	clk.Advance(59 * time.Second)
	if w := get(b, s.ID); w.Code != http.StatusOK {
		t.Fatalf("before expiry: %d", w.Code)
	}
	s = store(t, b, map[string]any{"ttl": 60})
	clk.Advance(60 * time.Second)
	if w := get(b, s.ID); w.Code != http.StatusNotFound {
		t.Errorf("at expiry, before any purge: %d, want 404", w.Code)
	}
}

func TestUnknownIndistinguishableFromConsumed(t *testing.T) {
	b, clk := newTest(t, Config{})
	consumed := store(t, b, map[string]any{"max_uses": 1})
	get(b, consumed.ID)
	expired := store(t, b, map[string]any{"ttl": 60})
	clk.Advance(2 * time.Minute)

	never := get(b, "AAAAAAAAAAAAAAAAAAAAAA")
	for name, w := range map[string]*httptest.ResponseRecorder{
		"consumed": get(b, consumed.ID),
		"expired":  get(b, expired.ID),
	} {
		if w.Code != never.Code || w.Body.String() != never.Body.String() {
			t.Errorf("%s: %d %q; never existed: %d %q", name, w.Code, w.Body, never.Code, never.Body)
		}
		for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control"} {
			if w.Header().Get(h) != never.Header().Get(h) {
				t.Errorf("%s: %s differs", name, h)
			}
		}
	}
}

func TestNeverCacheable(t *testing.T) {
	b, _ := newTest(t, Config{})
	s := store(t, b, nil)
	for _, w := range []*httptest.ResponseRecorder{get(b, s.ID), get(b, s.ID), post(b, map[string]any{"c": ciphertext})} {
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control %q", got)
		}
		if got := w.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("Referrer-Policy %q", got)
		}
		if got := w.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type %q", got)
		}
	}
}

// TestConcurrentSingleUse races N fetches of one single-use invitation:
// exactly one may win.
func TestConcurrentSingleUse(t *testing.T) {
	b, _ := newTest(t, Config{})
	srv := httptest.NewServer(b)
	defer srv.Close()
	for round := range 20 {
		s := store(t, b, map[string]any{"max_uses": 1})
		const n = 32
		var ok, gone atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				resp, err := http.Get(srv.URL + "/api/i/" + s.ID)
				if err != nil {
					t.Error(err)
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				switch resp.StatusCode {
				case http.StatusOK:
					ok.Add(1)
				case http.StatusNotFound:
					gone.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if ok.Load() != 1 || gone.Load() != n-1 {
			t.Fatalf("round %d: %d fetches succeeded and %d were refused, want 1 and %d", round, ok.Load(), gone.Load(), n-1)
		}
	}
}

// DELETE /api/i/{id}

func TestCancelsWithRightToken(t *testing.T) {
	b, _ := newTest(t, Config{})
	s := store(t, b, nil)
	w := del(b, s.ID, s.DeleteToken)
	if w.Code != http.StatusOK || w.Body.String() != `{"deleted":true}` {
		t.Fatalf("DELETE: %d %s", w.Code, w.Body)
	}
	if w := get(b, s.ID); w.Code != http.StatusNotFound {
		t.Errorf("GET after DELETE: %d", w.Code)
	}
	if w := del(b, s.ID, s.DeleteToken); w.Code != http.StatusNotFound {
		t.Errorf("DELETE twice: %d", w.Code)
	}
}

func TestRefusesWrongOrMissingToken(t *testing.T) {
	b, _ := newTest(t, Config{})
	s := store(t, b, nil)
	if w := del(b, s.ID, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", w.Code)
	}
	if w := do(b, http.MethodDelete, "/api/i/"+s.ID, nil, map[string]string{"Authorization": "Basic " + s.DeleteToken}); w.Code != http.StatusUnauthorized {
		t.Errorf("not a bearer token: %d, want 401", w.Code)
	}
	if w := del(b, s.ID, "wrong-token"); w.Code != http.StatusForbidden {
		t.Errorf("wrong token: %d, want 403", w.Code)
	}
	// Another invitation's token is just as wrong.
	other := store(t, b, nil)
	if w := del(b, s.ID, other.DeleteToken); w.Code != http.StatusForbidden {
		t.Errorf("another invitation's token: %d, want 403", w.Code)
	}
	// The invitation must survive a failed cancellation.
	if w := get(b, s.ID); w.Code != http.StatusOK {
		t.Errorf("GET after failed DELETEs: %d", w.Code)
	}
}

// Surface

func TestNoListingEndpoint(t *testing.T) {
	b, _ := newTest(t, Config{})
	store(t, b, nil)
	for _, path := range []string{"/api/i", "/api/i/", "/api", "/", "/api/i/a/b", "/api/i/%41AAA"} {
		if w := do(b, http.MethodGet, path, nil, nil); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, w.Code)
		}
	}
	for _, m := range []string{http.MethodPut, http.MethodPatch} {
		if w := do(b, m, "/api/i", []byte(`{}`), nil); w.Code != http.StatusNotFound {
			t.Errorf("%s /api/i: %d, want 404", m, w.Code)
		}
	}
	long := strings.Repeat("A", 65)
	if w := get(b, long); w.Code != http.StatusNotFound {
		t.Errorf("65-character id: %d", w.Code)
	}
}

func TestPreflight(t *testing.T) {
	b, _ := newTest(t, Config{})
	w := do(b, http.MethodOptions, "/api/i", nil, nil)
	if w.Code != http.StatusNoContent {
		t.Errorf("OPTIONS: %d", w.Code)
	}
	h := w.Header()
	for k, v := range map[string]string{
		"Access-Control-Allow-Origin":  "*",
		"Access-Control-Allow-Methods": "GET, POST, DELETE, OPTIONS",
		"Access-Control-Allow-Headers": "Content-Type, Authorization",
		"Access-Control-Max-Age":       "86400",
	} {
		if h.Get(k) != v {
			t.Errorf("%s: %q, want %q", k, h.Get(k), v)
		}
	}
	o, _ := newTest(t, Config{AllowedOrigin: "https://catdrop.example"})
	if got := do(o, http.MethodGet, "/api/i/x", nil, nil).Header().Get("Access-Control-Allow-Origin"); got != "https://catdrop.example" {
		t.Errorf("configured origin: %q", got)
	}
}

func TestCleanupRemovesExpired(t *testing.T) {
	b, clk := newTest(t, Config{})
	short := store(t, b, map[string]any{"ttl": 60})
	long := store(t, b, map[string]any{"ttl": 3600})
	clk.Advance(2 * time.Minute)
	b.Purge()
	if _, ok := b.invites[short.ID]; ok {
		t.Error("an expired invitation survived the purge")
	}
	if _, ok := b.invites[long.ID]; !ok {
		t.Error("a live invitation was purged")
	}
}

// TestJanitorRuns checks the background purge, on the real clock.
func TestJanitorRuns(t *testing.T) {
	clk := &clock{now: time.Unix(1_800_000_000, 0)}
	b := New(Config{Now: clk.Now, JanitorInterval: 10 * time.Millisecond})
	defer b.Close()
	store(t, b, map[string]any{"ttl": 60})
	clk.Advance(time.Hour)
	deadline := time.Now().Add(5 * time.Second)
	for b.Len() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the janitor never purged an expired invitation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestCap refuses new invitations once the store is full, makes room by
// purging expired ones, and frees a slot when one is consumed.
func TestCap(t *testing.T) {
	var logged []string
	b, clk := newTest(t, Config{MaxInvites: 3, Logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }})
	short := store(t, b, map[string]any{"ttl": 60})
	store(t, b, nil)
	s3 := store(t, b, nil)
	w := post(b, map[string]any{"c": ciphertext})
	if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "full") {
		t.Fatalf("over the cap: %d %s", w.Code, w.Body)
	}
	post(b, map[string]any{"c": ciphertext})
	if len(logged) != 1 {
		t.Errorf("logged %q, want one line however many are refused", logged)
	}
	// Consuming one frees its slot.
	get(b, s3.ID)
	store(t, b, nil)
	// An expired one is purged to make room, without waiting for the
	// janitor.
	clk.Advance(2 * time.Minute)
	store(t, b, nil)
	if _, ok := b.invites[short.ID]; ok {
		t.Error("the expired invitation was not purged to make room")
	}
	if b.Len() != 3 {
		t.Errorf("%d stored, want 3", b.Len())
	}
}

// Helpers

func TestBase64RoundTrip(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 16, 255} {
		p := make([]byte, n)
		rand.Read(p)
		got, err := b64urlDecode(b64urlEncode(p))
		if err != nil || !bytes.Equal(got, p) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	if s := b64urlEncode(all); !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(s) {
		t.Errorf("not URL safe: %s", s)
	}
	// The Worker's decoder also takes standard base64, padded.
	if got, err := b64urlDecode("+/8="); err != nil || !bytes.Equal(got, []byte{0xfb, 0xff}) {
		t.Errorf("standard base64: %v %v", got, err)
	}
}

// TestInviteClientShapes decodes replies the way internal/invite does, so a
// drift in a field name fails here before it fails in the field.
func TestInviteClientShapes(t *testing.T) {
	b, _ := newTest(t, Config{})
	w := post(b, map[string]any{"c": ciphertext, "ttl": 3600, "max_uses": 2})
	var put struct {
		ID          string `json:"id"`
		DeleteToken string `json:"delete_token"`
		TTL         int    `json:"ttl"`
	}
	dec := json.NewDecoder(w.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&put); err != nil || put.ID == "" || put.DeleteToken == "" || put.TTL != 3600 {
		t.Fatalf("put reply: %v %+v", err, put)
	}
	w = get(b, put.ID)
	var got struct {
		C             string `json:"c"`
		UsesRemaining int    `json:"uses_remaining"`
	}
	dec = json.NewDecoder(w.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil || got.C != ciphertext || got.UsesRemaining != 1 {
		t.Fatalf("get reply: %v %+v", err, got)
	}
}
