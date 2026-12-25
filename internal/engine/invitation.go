//go:build !js

package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kirillleventcov/catdrop/internal/human"
	"github.com/kirillleventcov/catdrop/internal/invite"
	"github.com/kirillleventcov/catdrop/internal/transport"
)

// invitationMaxAge is how long a fetched invitation is kept for reopening.
// It only works while its sender runs, which is usually far less than this.
const invitationMaxAge = 7 * 24 * time.Hour

// maxBrokerUses is the most fetches a broker will count for one invitation.
const maxBrokerUses = 100

// published is an invitation that has been handed out.
type published struct {
	text string // what the recipient is given
	kind string // "link" or "direct"
	// cancel withdraws a stored invitation. It is nil for a direct one.
	cancel func()
}

// publishOptions says how an invitation should be handed out.
type publishOptions struct {
	payload *invite.Payload
	// broker is the base URL to store a sealed copy at, or "" for none.
	broker string
	hc     *http.Client
	ttl    time.Duration
	// recipients is how many people the invitation admits; 0 is no limit.
	recipients int
	em         *emitter
}

// publish turns a payload into the text a recipient is given.
//
// With a broker and a bounded number of recipients, that is a short link: the
// broker stores a sealed copy it cannot read and counts the fetches. An
// invitation for anyone cannot be counted, so it is handed out whole, as a
// page address when there is a broker to serve the page and as a bare
// catdrop1_ string otherwise. So is one that has to outlive what the broker
// will keep: a short link would stop opening while the sender still promised
// that it worked.
func publish(ctx context.Context, o publishOptions) (*published, error) {
	if o.broker == "" {
		direct, err := invite.EncodeDirect(o.payload)
		if err != nil {
			return nil, err
		}
		return &published{text: direct, kind: "direct"}, nil
	}
	if o.recipients == 0 || o.recipients > maxBrokerUses {
		return publishWhole(o)
	}

	key, err := invite.NewKey()
	if err != nil {
		return nil, err
	}
	sealed, err := invite.Seal(key, o.payload)
	if err != nil {
		return nil, err
	}
	b := &invite.Broker{BaseURL: o.broker, HTTPClient: o.hc}
	res, err := b.Put(ctx, sealed, o.ttl, o.recipients)
	if err != nil {
		return nil, err
	}
	id, del := res.ID, res.DeleteToken
	withdraw := func() {
		// Deleting the stored ciphertext stops anyone NEW from fetching
		// the invitation. It does not revoke the token for anyone who
		// already did; only the sender's process exiting does that.
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		b.Delete(cctx, id, del)
	}
	if kept := res.Kept(o.ttl); kept < o.ttl.Truncate(time.Second) {
		withdraw()
		o.em.infof("%s keeps a short link for %s at most, and this invitation lasts longer, "+
			"so here is the whole of it, which works for as long as this end does", o.broker, human.Duration(kept))
		return publishWhole(o)
	}
	link, err := invite.URL(o.broker, res.ID, key)
	if err != nil {
		withdraw()
		return nil, err
	}
	return &published{text: link, kind: "link", cancel: withdraw}, nil
}

// publishWhole hands out the whole invitation as a page address: nothing is
// stored anywhere, and it works for as long as the sender does.
func publishWhole(o publishOptions) (*published, error) {
	direct, err := invite.EncodeDirect(o.payload)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(o.broker)
	if err != nil {
		return nil, fmt.Errorf("bad broker URL: %w", err)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/"
	u.Fragment = direct
	return &published{text: u.String(), kind: "direct"}, nil
}

// directFromText returns the catdrop1_ string inside s, if s is a direct
// invitation: either the bare string, or a page address that carries it
// after the '#'.
func directFromText(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if invite.IsDirect(s) {
		return s, true
	}
	if i := strings.IndexByte(s, '#'); i >= 0 && invite.IsDirect(s[i+1:]) {
		return s[i+1:], true
	}
	return "", false
}

// linkBase returns the broker base URL a link invitation names, or "" if text
// is not a link.
func linkBase(text string) string {
	if _, ok := directFromText(text); ok {
		return ""
	}
	base, _, _, err := invite.ParseURL(strings.TrimSpace(text))
	if err != nil {
		return ""
	}
	return base
}

// resolve turns invitation text into its payload, fetching and decrypting it
// from the broker when it is a link.
//
// A link's sealed invitation is kept in cache, if non-nil, and reopened from
// there next time. Fetching consumes a use, and a single-use link has none
// left after the first, so without the copy an interrupted transfer could
// never be resumed with the link it came from. done drops the copy; call it
// once the transfer has finished.
func resolve(ctx context.Context, text string, hc *http.Client, cache *invite.Cache, em *emitter) (p *invite.Payload, done func(), err error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil, errors.New("no invitation was given")
	}
	if direct, ok := directFromText(text); ok {
		p, err := invite.DecodeDirect(direct)
		if err != nil {
			// The decoder's own words are about base64 and JSON. What
			// happened is nearly always a string cut short in copying.
			return nil, nil, errors.New("that is not a whole invitation; copy all of it, from catdrop1_ to its last character")
		}
		return p, func() {}, nil
	}
	if !strings.Contains(text, "://") {
		return nil, nil, errors.New("that is not an invitation: one is a link, with everything after its '#', or a string that starts with catdrop1_")
	}
	base, id, key, err := invite.ParseURL(strings.TrimSpace(text))
	if err != nil {
		return nil, nil, err
	}
	done = func() { cache.Forget(base, id) }

	if sealed, ok := cache.Load(base, id); ok {
		if p, err := invite.Open(key, sealed); err == nil {
			em.infof("reopening this invitation from the copy kept when it was first opened")
			return p, done, nil
		}
		// A copy this link's key does not open belongs to no link the user
		// has: drop it and ask the broker.
		cache.Forget(base, id)
	}

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	b := &invite.Broker{BaseURL: base, HTTPClient: hc}
	// Fetching consumes a use. If that was the last, the stored copy is gone
	// after this, which stops anyone else from opening the link but does NOT
	// stop us from reconnecting: the token is already in hand.
	c, left, err := b.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	p, err = invite.Open(key, c)
	if err != nil {
		return nil, nil, err
	}
	kept := false
	if cache != nil {
		if err := cache.Store(base, id, c); err != nil {
			em.warnf("could not keep a copy of this invitation (%v), so this link will not reopen it", err)
		} else {
			kept = true
		}
	}
	if left <= 0 {
		if kept {
			em.infof("this link is used up now, but this machine can open it again " +
				"until the transfer completes")
		} else {
			em.infof("this invitation has now been consumed and cannot be opened again")
		}
	}
	return p, done, nil
}

// invitationCache returns where fetched invitations are kept for reopening,
// or nil to keep none.
func invitationCache(ephemeral bool) *invite.Cache {
	if ephemeral {
		// A throwaway identity cannot reconnect to a sender that locked to
		// it anyway, and the point of asking for one is to leave nothing
		// behind.
		return nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	c := &invite.Cache{Dir: filepath.Join(dir, "catdrop", "invitations")}
	c.Prune(invitationMaxAge)
	return c
}

// DefaultIdentityPath returns where this machine's persistent client identity
// is kept, or "" if there is nowhere to keep one.
func DefaultIdentityPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "catdrop", "client.key")
}

// LoadOrCreateIdentity returns the persistent client identity at path,
// creating it on first use. created reports whether it was just made.
//
// Persistence matters beyond convenience: once a sender has bound its
// invitation to this client, a reconnect must present the same key or it is
// dropped silently at the handshake. That is what makes resume work across a
// dropped connection.
func LoadOrCreateIdentity(path string) (id *transport.ClientIdentity, created bool, err error) {
	if path == "" {
		return transport.NewClientIdentity(), false, nil
	}
	b, err := os.ReadFile(path)
	if err == nil {
		id := &transport.ClientIdentity{}
		if err := id.UnmarshalText([]byte(strings.TrimSpace(string(b)))); err != nil {
			return nil, false, fmt.Errorf("parsing identity %s: %w", path, err)
		}
		return id, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("reading identity: %w", err)
	}

	id = transport.NewClientIdentity()
	text, err := id.MarshalText()
	if err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, fmt.Errorf("%w", err)
	}
	if err := os.WriteFile(path, append(text, '\n'), 0o600); err != nil {
		return nil, false, fmt.Errorf("writing identity: %w", err)
	}
	return id, true, nil
}
