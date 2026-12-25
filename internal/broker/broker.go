// Package broker is catdrop's invitation broker as an http.Handler: a port
// of the Cloudflare Worker in worker/src/index.ts that keeps its store in
// memory, so that one catnode process can serve it beside a relay.
//
// It delivers an invitation from sender to recipient without being able to
// read it. What it stores is a blob encrypted under a key that only ever
// travels in a URL fragment, which browsers do not transmit to servers. The
// broker therefore holds ciphertext and an opaque id, and holding both is not
// enough to recover anything. File data never touches it.
//
// What it deliberately does not store: sender address, recipient address,
// user agent, referrer, or any timestamp beyond the invitation's expiry.
//
// The routes, JSON shapes, status codes and limits are the Worker's, so the
// CLI client (internal/invite) and the browser client talk to either one
// unchanged; worker/test/broker.test.ts is the conformance spec, ported in
// broker_test.go. Where this differs, it is because memory is not a database:
//
//   - The store is lost on restart. That is the intended trade-off: an
//     invitation lives at most a day, and what actually carries a transfer is
//     the sender's process, which a lost link does not stop. A sender whose
//     link vanished can print a new one; nothing on disk can ever leak.
//   - It holds at most Config.MaxInvites invitations, and refuses new ones with
//     507 Insufficient Storage when full, so a flood cannot exhaust the
//     node's memory. 507 rather than 429 because the cause is the node, not
//     the caller: a client retrying after a pause is not the fix.
//   - The rate limiter's salt is random per process. The Worker refuses
//     writes when no salt is configured; here one always exists, and a
//     restart starting fresh counters is harmless.
//   - IPv6 sources are counted per /64, since that is what one subscriber
//     usually holds; per address, one machine could post without limit.
package broker

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MaxCiphertext is the largest sealed invitation stored. It matches
	// internal/invite's own cap.
	MaxCiphertext = 4 << 10

	// MaxBody bounds a request body, leaving room for base64 expansion and
	// JSON framing.
	MaxBody = 8 << 10

	// MinTTL is the shortest lifetime an invitation is given.
	MinTTL = 60 * time.Second

	// DefaultTTL is the lifetime of an invitation that asks for none.
	DefaultTTL = time.Hour

	// DefaultMaxTTL is the longest lifetime granted unless configured.
	DefaultMaxTTL = 24 * time.Hour

	// DefaultMaxInvites caps the store unless configured. At the worst case
	// of a full-size blob each, that is about 210 MiB; real sealed
	// invitations are a few hundred bytes.
	DefaultMaxInvites = 50_000

	// DefaultRateLimit and DefaultRateWindow allow each source 20 stored
	// invitations per five minutes, as the Worker does.
	DefaultRateLimit  = 20
	DefaultRateWindow = 5 * time.Minute

	// DefaultJanitorInterval is how often expired entries are purged.
	DefaultJanitorInterval = time.Minute

	// maxUses bounds max_uses.
	maxUses = 100

	// maxCounters bounds the rate limiter's table. Counters expire with
	// their window, so reaching this takes that many distinct sources
	// within one window; past it, posts are refused rather than letting
	// the table grow without bound.
	maxCounters = 200_000
)

// Config configures a Broker. The zero value is usable.
type Config struct {
	// MaxTTL is the longest lifetime granted; longer requests are clamped
	// to it. Zero means DefaultMaxTTL. Values under MinTTL are raised to it.
	MaxTTL time.Duration

	// MaxInvites caps how many invitations are held at once. Zero means
	// DefaultMaxInvites.
	MaxInvites int

	// RateLimit is how many invitations one source may store per
	// RateWindow. Zero means DefaultRateLimit.
	RateLimit int

	// RateWindow is the rate limiter's fixed window. Zero means
	// DefaultRateWindow.
	RateWindow time.Duration

	// AllowedOrigin is the CORS Access-Control-Allow-Origin value. Empty
	// means "*", which is safe here: every response is either public by
	// construction (ciphertext) or bound to a token the caller holds.
	AllowedOrigin string

	// ClientIPHeader, if set, names a request header that carries the
	// client's address, such as X-Forwarded-For, to rate limit by instead
	// of the connection's own address. Set it only when every request
	// arrives through a proxy that sets that header itself: otherwise any
	// client can claim a fresh address per request and the limit means
	// nothing. When the header holds a list, the last entry is used, which
	// is the one the nearest proxy added. Requests without it fall back to
	// the connection's address.
	ClientIPHeader string

	// JanitorInterval is how often expired invitations and counters are
	// purged. Expiry is enforced on read regardless, so this only bounds
	// memory. Zero means DefaultJanitorInterval; negative disables the
	// janitor, for tests that call Purge themselves.
	JanitorInterval time.Duration

	// Now returns the current time. Nil means time.Now. For tests.
	Now func() time.Time

	// Logf, if set, receives internal errors. Nothing passed to it names a
	// client or an invitation.
	Logf func(format string, args ...any)
}

// Broker is the invitation broker. It is an http.Handler serving /api/i and
// /api/i/{id}; mount it at those paths of the origin that also serves the
// web app, since clients derive the API from the link's base URL.
type Broker struct {
	maxTTL     time.Duration
	maxInvites int
	rateLimit  int
	rateWindow time.Duration
	origin     string
	ipHeader   string
	now        func() time.Time
	logf       func(format string, args ...any)

	// salt keys the rate limiter's HMAC. It never leaves the process, so
	// the counters cannot be linked back to an address even by someone
	// reading this process's memory after it is gone.
	salt [32]byte

	mu       sync.Mutex
	invites  map[string]*invite
	counters map[string]*counter
	// lastFullWarn is when a full store was last logged.
	lastFullWarn time.Time

	stop      chan struct{}
	closeOnce sync.Once
	done      chan struct{}
}

// invite is everything the broker knows about an invitation, and that is
// deliberately almost nothing.
type invite struct {
	ciphertext    []byte
	expires       time.Time
	usesRemaining int
	deleteHash    [sha256.Size]byte // SHA-256 of the delete token
}

// counter counts one source's posts in one window. Its key is an HMAC of
// the source and the window; the source itself is not kept.
type counter struct {
	count   int
	expires time.Time
}

// New returns a broker. Its janitor runs until Close.
func New(cfg Config) *Broker {
	b := &Broker{
		maxTTL:     cfg.MaxTTL,
		maxInvites: cfg.MaxInvites,
		rateLimit:  cfg.RateLimit,
		rateWindow: cfg.RateWindow,
		origin:     cfg.AllowedOrigin,
		ipHeader:   cfg.ClientIPHeader,
		now:        cfg.Now,
		logf:       cfg.Logf,
		invites:    map[string]*invite{},
		counters:   map[string]*counter{},
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	if b.maxTTL == 0 {
		b.maxTTL = DefaultMaxTTL
	}
	b.maxTTL = max(b.maxTTL, MinTTL)
	if b.maxInvites <= 0 {
		b.maxInvites = DefaultMaxInvites
	}
	if b.rateLimit <= 0 {
		b.rateLimit = DefaultRateLimit
	}
	if b.rateWindow <= 0 {
		b.rateWindow = DefaultRateWindow
	}
	if b.origin == "" {
		b.origin = "*"
	}
	if b.now == nil {
		b.now = time.Now
	}
	if b.logf == nil {
		b.logf = func(string, ...any) {}
	}
	rand.Read(b.salt[:])

	every := cfg.JanitorInterval
	if every == 0 {
		every = DefaultJanitorInterval
	}
	if every < 0 {
		close(b.done)
		return b
	}
	go b.janitor(every)
	return b
}

// Close stops the janitor. The broker still answers requests afterwards.
func (b *Broker) Close() error {
	b.closeOnce.Do(func() { close(b.stop) })
	<-b.done
	return nil
}

func (b *Broker) janitor(every time.Duration) {
	defer close(b.done)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-t.C:
			b.Purge()
		}
	}
}

// Purge drops expired invitations and rate-limit counters now. The janitor
// calls it periodically.
func (b *Broker) Purge() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.purgeLocked(b.now())
}

func (b *Broker) purgeLocked(now time.Time) {
	for id, inv := range b.invites {
		if !now.Before(inv.expires) {
			delete(b.invites, id)
		}
	}
	for k, c := range b.counters {
		if !now.Before(c.expires) {
			delete(b.counters, k)
		}
	}
}

// Len returns how many invitations are held, expired ones included until
// they are purged.
func (b *Broker) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.invites)
}

// idPath matches /api/i/{id}. An id is 128 bits of base64url; the bound is
// the Worker's.
var idPath = regexp.MustCompile(`^/api/i/([A-Za-z0-9_-]{1,64})$`)

// ServeHTTP serves the broker's API.
func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		b.cors(w.Header())
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// The escaped path, as the Worker matches URL.pathname: an id spelled
	// with percent-escapes is not an id.
	path := r.URL.EscapedPath()
	if path == "/api/i" && r.Method == http.MethodPost {
		b.handlePut(w, r)
		return
	}
	if m := idPath.FindStringSubmatch(path); m != nil {
		switch r.Method {
		case http.MethodGet:
			b.handleGet(w, m[1])
			return
		case http.MethodDelete:
			b.handleDelete(w, r, m[1])
			return
		}
	}
	// There is no listing endpoint, by design. An id is 128 bits of
	// entropy and is the only way to reach an invitation.
	b.fail(w, http.StatusNotFound, "not found")
}

// handlePut serves POST /api/i: store a sealed invitation.
func (b *Broker) handlePut(w http.ResponseWriter, r *http.Request) {
	if !b.underRateLimit(r) {
		// Without this the broker is free anonymous storage for anyone.
		b.fail(w, http.StatusTooManyRequests, "too many requests")
		return
	}

	if r.ContentLength > MaxBody {
		b.fail(w, http.StatusRequestEntityTooLarge, "body too large")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
	if err != nil {
		b.fail(w, http.StatusBadRequest, "malformed JSON")
		return
	}
	if len(body) > MaxBody {
		b.fail(w, http.StatusRequestEntityTooLarge, "body too large")
		return
	}

	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		var v any
		if json.Unmarshal(body, &v) == nil {
			// Valid JSON that is not an object has no "c" either.
			b.fail(w, http.StatusBadRequest, "missing ciphertext")
			return
		}
		b.fail(w, http.StatusBadRequest, "malformed JSON")
		return
	}
	var c string
	if raw, ok := parsed["c"]; !ok || json.Unmarshal(raw, &c) != nil {
		b.fail(w, http.StatusBadRequest, "missing ciphertext")
		return
	}
	ciphertext, err := b64urlDecode(c)
	if err != nil {
		b.fail(w, http.StatusBadRequest, "malformed ciphertext")
		return
	}
	if len(ciphertext) == 0 || len(ciphertext) > MaxCiphertext {
		b.fail(w, http.StatusBadRequest, fmt.Sprintf("ciphertext must be 1..%d bytes", MaxCiphertext))
		return
	}

	maxTTL := int64(b.maxTTL / time.Second)
	minTTL := int64(MinTTL / time.Second)
	// The Worker does not clamp its fallback; here a MaxTTL under an hour
	// bounds a request that names no TTL as well.
	ttl := clampInt(parsed["ttl"], minTTL, maxTTL, min(int64(DefaultTTL/time.Second), maxTTL))
	uses := clampInt(parsed["max_uses"], 1, maxUses, 1)

	id := b64urlEncode(randomBytes(16)) // 128 bits
	deleteToken := b64urlEncode(randomBytes(32))
	inv := &invite{
		ciphertext:    ciphertext,
		expires:       b.now().Add(time.Duration(ttl) * time.Second),
		usesRemaining: int(uses),
		deleteHash:    sha256.Sum256([]byte(deleteToken)),
	}

	b.mu.Lock()
	if len(b.invites) >= b.maxInvites {
		b.purgeLocked(b.now())
	}
	full := len(b.invites) >= b.maxInvites
	if !full {
		b.invites[id] = inv
	}
	// Said once a minute at most: a flood would otherwise fill the log.
	warn := full && b.now().Sub(b.lastFullWarn) >= time.Minute
	if warn {
		b.lastFullWarn = b.now()
	}
	b.mu.Unlock()
	if warn {
		b.logf("broker: refusing invitations: the store holds its limit of %d", b.maxInvites)
	}
	if full {
		b.fail(w, http.StatusInsufficientStorage, "broker is full")
		return
	}

	b.json(w, http.StatusOK, struct {
		ID          string `json:"id"`
		DeleteToken string `json:"delete_token"`
		// TTL is the lifetime granted, which may be shorter than the one
		// asked for: a sender that is told can hand out something that
		// lasts, and one that is not promises a link that dies early.
		TTL int64 `json:"ttl"`
	}{id, deleteToken, ttl})
}

// handleGet serves GET /api/i/{id}: fetch a sealed invitation, consuming one
// use.
//
// The check, the decrement and the read happen under one lock, so two
// simultaneous fetches of a single-use invitation cannot both succeed. That
// atomicity is the whole point of burn-on-read.
func (b *Broker) handleGet(w http.ResponseWriter, id string) {
	b.mu.Lock()
	inv := b.invites[id]
	var c []byte
	var remaining int
	ok := inv != nil && inv.usesRemaining > 0 && b.now().Before(inv.expires)
	if ok {
		inv.usesRemaining--
		c, remaining = inv.ciphertext, inv.usesRemaining
		if remaining <= 0 {
			delete(b.invites, id)
		}
	}
	b.mu.Unlock()

	if !ok {
		// Expired, already consumed, or never existed. One answer for all
		// three: distinguishing them would confirm that an id was once
		// valid.
		b.fail(w, http.StatusNotFound, "not found")
		return
	}
	b.json(w, http.StatusOK, struct {
		C             string `json:"c"`
		UsesRemaining int    `json:"uses_remaining"`
	}{b64urlEncode(c), remaining})
}

// handleDelete serves DELETE /api/i/{id}: cancel an invitation.
//
// This stops anyone new from fetching the invitation. It does NOT revoke the
// tailcat token inside it: a recipient who already fetched it keeps a working
// capability until the sender's process exits.
func (b *Broker) handleDelete(w http.ResponseWriter, r *http.Request, id string) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		b.fail(w, http.StatusUnauthorized, "missing delete token")
		return
	}
	given := sha256.Sum256([]byte(token))

	b.mu.Lock()
	inv := b.invites[id]
	// An expired invitation the janitor has not reached yet is gone as far
	// as GET is concerned, so it is gone here too.
	found := inv != nil && b.now().Before(inv.expires)
	match := found && subtle.ConstantTimeCompare(given[:], inv.deleteHash[:]) == 1
	if match {
		delete(b.invites, id)
	}
	b.mu.Unlock()

	switch {
	case !found:
		b.fail(w, http.StatusNotFound, "not found")
	case !match:
		b.fail(w, http.StatusForbidden, "wrong delete token")
	default:
		b.json(w, http.StatusOK, struct {
			Deleted bool `json:"deleted"`
		}{true})
	}
}

// underRateLimit counts posts per source without storing the source.
//
// The counter key is an HMAC of the source under a per-process salt, bucketed
// by time window. That resolves the tension between "rate limit by IP" and
// "never keep an address": the keys cannot be linked back to an address
// without the salt, which never leaves the process, and they expire with the
// window.
func (b *Broker) underRateLimit(r *http.Request) bool {
	now := b.now()
	window := int64(b.rateWindow / time.Second)
	if window <= 0 {
		window = 1
	}
	bucket := now.Unix() / window
	mac := hmac.New(sha256.New, b.salt[:])
	mac.Write([]byte(b.source(r)))
	var bb [8]byte
	binary.BigEndian.PutUint64(bb[:], uint64(bucket))
	mac.Write([]byte{'|'})
	mac.Write(bb[:])
	key := hex.EncodeToString(mac.Sum(nil))

	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.counters[key]
	if c == nil {
		if len(b.counters) >= maxCounters {
			b.purgeLocked(now)
			if len(b.counters) >= maxCounters {
				return false
			}
		}
		c = &counter{expires: time.Unix((bucket+1)*window, 0)}
		b.counters[key] = c
	}
	c.count++
	return c.count <= b.rateLimit
}

// source returns what the rate limiter counts a request against: the
// client's address, with an IPv6 address cut to its /64.
func (b *Broker) source(r *http.Request) string {
	s := ""
	if b.ipHeader != "" {
		if v := r.Header.Values(b.ipHeader); len(v) > 0 {
			last := v[len(v)-1]
			if i := strings.LastIndexByte(last, ','); i >= 0 {
				last = last[i+1:]
			}
			s = strings.TrimSpace(last)
		}
	}
	if s == "" {
		s = r.RemoteAddr
		if host, _, err := net.SplitHostPort(s); err == nil {
			s = host
		}
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		// Not an address (a test's "pipe", say); counted as it is.
		return s
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		p, _ := addr.Prefix(64)
		return p.String()
	}
	return addr.String()
}

func (b *Broker) cors(h http.Header) {
	h.Set("Access-Control-Allow-Origin", b.origin)
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	h.Set("Access-Control-Max-Age", "86400")
}

func (b *Broker) json(w http.ResponseWriter, status int, body any) {
	out, err := json.Marshal(body)
	if err != nil {
		// Never echo an internal error back: it would be the one channel
		// that reports on stored data.
		b.logf("broker: encoding a reply: %v", err)
		status, out = http.StatusInternalServerError, []byte(`{"error":"internal error"}`)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	// Nothing here should ever be cached: a burned invitation must not be
	// served again from an intermediary.
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Length", strconv.Itoa(len(out)))
	b.cors(h)
	w.WriteHeader(status)
	w.Write(out)
}

func (b *Broker) fail(w http.ResponseWriter, status int, msg string) {
	b.json(w, status, struct {
		Error string `json:"error"`
	}{msg})
}

// clampInt interprets v the way the Worker's Number(v) does, for the values
// a client could plausibly send, and clamps it to lo..hi. A missing value,
// or one Number would make NaN of, gives fallback.
func clampInt(v json.RawMessage, lo, hi, fallback int64) int64 {
	if v == nil {
		return fallback
	}
	var x any
	if json.Unmarshal(v, &x) != nil {
		return fallback
	}
	var f float64
	switch x := x.(type) {
	case nil:
		f = 0 // Number(null)
	case bool:
		if x {
			f = 1
		}
	case float64:
		f = x
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			f = 0 // Number("")
		} else if n, err := strconv.ParseFloat(s, 64); err == nil {
			f = n
		} else {
			return fallback
		}
	default:
		return fallback
	}
	if math.IsNaN(f) {
		return fallback
	}
	f = math.Floor(f)
	if f <= float64(lo) {
		return lo
	}
	if f >= float64(hi) {
		return hi
	}
	return int64(f)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// b64urlEncode is unpadded base64url, as the Worker writes it.
func b64urlEncode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// b64urlDecode accepts what the Worker's decoder does: base64url or standard
// base64, padded or not.
func b64urlDecode(s string) ([]byte, error) {
	s = strings.NewReplacer("-", "+", "_", "/").Replace(s)
	s = strings.TrimRight(s, "=")
	b, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.New("broker: malformed base64")
	}
	return b, nil
}
