// Package invite implements catdrop's sealed invitation: the fragment-key
// construction that lets a broker deliver a tailcat token it cannot read.
//
// The shape is the one PrivateBin and similar use. The invitation is
// encrypted client-side under a key that lives only in the URL fragment, and
// browsers never transmit a fragment to the server. The broker therefore
// stores ciphertext and an opaque id, and holds nothing that would let it, or
// anyone who reads its storage, recover the token.
package invite

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"
)

// Version is the invitation payload version.
const Version = 1

// KeySize is the length of the fragment key.
const KeySize = chacha20poly1305.KeySize // 32

// SecretSize is the length of the session secret carried in an invitation.
const SecretSize = 32

// MaxCiphertext caps a sealed invitation. The broker rejects anything larger;
// keeping the cap here too means an over-long hint fails locally with a clear
// message rather than as an HTTP error.
const MaxCiphertext = 4 << 10

// Payload is the plaintext sealed inside an invitation.
type Payload struct {
	V int `json:"v"`

	// Token is the tailcat bearer capability.
	Token string `json:"token"`

	// SessionSecret is the base64url-encoded secret the recipient presents in
	// HELLO.
	SessionSecret string `json:"session_secret"`

	// Port is the TCP port served inside the tunnel.
	Port uint16 `json:"port"`

	// Hint describes what is on offer, so the recipient sees what they are
	// about to accept before connecting.
	//
	// It is the one field visible to anyone who obtains both the id and the
	// fragment key, so keep it short and non-identifying.
	Hint string `json:"hint,omitempty"`

	// Allowlisted is set when the sender admits only recipient keys it was
	// given in advance (catdrop send --allow). Such a recipient has to present
	// its own persistent key, not one derived for this invitation.
	//
	// It is optional, so an invitation without it still opens everywhere.
	Allowlisted bool `json:"allowlisted,omitempty"`
}

// Key is the 256-bit fragment key.
type Key [KeySize]byte

// NewKey returns a fresh random fragment key.
func NewKey() (Key, error) {
	var k Key
	if _, err := rand.Read(k[:]); err != nil {
		return k, fmt.Errorf("invite: generating key: %w", err)
	}
	return k, nil
}

// NewSecret returns a fresh random session secret.
func NewSecret() ([SecretSize]byte, error) {
	var s [SecretSize]byte
	if _, err := rand.Read(s[:]); err != nil {
		return s, fmt.Errorf("invite: generating session secret: %w", err)
	}
	return s, nil
}

// EncodeSecret renders a session secret for a Payload.
func EncodeSecret(s [SecretSize]byte) string { return b64.EncodeToString(s[:]) }

// DecodeSecret parses a Payload's session secret.
func DecodeSecret(s string) ([SecretSize]byte, error) {
	var out [SecretSize]byte
	b, err := b64.DecodeString(s)
	if err != nil {
		return out, fmt.Errorf("invite: malformed session secret: %w", err)
	}
	if len(b) != SecretSize {
		return out, fmt.Errorf("invite: session secret is %d bytes, want %d", len(b), SecretSize)
	}
	copy(out[:], b)
	return out, nil
}

var b64 = base64.RawURLEncoding

// String renders the fragment key for a URL fragment.
func (k Key) String() string { return b64.EncodeToString(k[:]) }

// ParseKey parses a base64url fragment key.
func ParseKey(s string) (Key, error) {
	var k Key
	b, err := b64.DecodeString(strings.TrimPrefix(s, "#"))
	if err != nil {
		return k, fmt.Errorf("invite: malformed key: %w", err)
	}
	if len(b) != KeySize {
		return k, fmt.Errorf("invite: key is %d bytes, want %d", len(b), KeySize)
	}
	copy(k[:], b)
	return k, nil
}

// Seal encrypts p under k, returning nonce || ciphertext.
func Seal(k Key, p *Payload) ([]byte, error) {
	if p.V == 0 {
		p.V = Version
	}
	pt, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("invite: %w", err)
	}
	aead, err := chacha20poly1305.NewX(k[:])
	if err != nil {
		return nil, fmt.Errorf("invite: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("invite: generating nonce: %w", err)
	}
	// Prefix the nonce so the sealed blob is self-contained; the key is the
	// only thing that has to travel separately.
	out := aead.Seal(nonce, nonce, pt, nil)
	if len(out) > MaxCiphertext {
		return nil, fmt.Errorf("invite: sealed invitation is %d bytes, cap is %d: shorten the hint",
			len(out), MaxCiphertext)
	}
	return out, nil
}

// Open decrypts a sealed invitation.
func Open(k Key, c []byte) (*Payload, error) {
	aead, err := chacha20poly1305.NewX(k[:])
	if err != nil {
		return nil, fmt.Errorf("invite: %w", err)
	}
	if len(c) < aead.NonceSize() {
		return nil, errors.New("invite: sealed invitation is truncated")
	}
	nonce, ct := c[:aead.NonceSize()], c[aead.NonceSize():]
	pt, err := aead.Open(nil, nonce, ct, nil)
	if err != nil {
		// Wrong key, or tampered ciphertext. They are indistinguishable here
		// and that is fine: both mean this link does not open this invitation.
		return nil, errors.New("invite: could not open this invitation (wrong link or corrupted data)")
	}
	var p Payload
	if err := json.Unmarshal(pt, &p); err != nil {
		return nil, fmt.Errorf("invite: malformed payload: %w", err)
	}
	if p.V != Version {
		return nil, fmt.Errorf("invite: payload version %d, want %d", p.V, Version)
	}
	if p.Token == "" {
		return nil, errors.New("invite: payload has no token")
	}
	if p.Port == 0 {
		return nil, errors.New("invite: payload has no port")
	}
	return &p, nil
}

// URL renders the user-facing invitation link.
//
// The fragment carries the key and is never sent to the broker by any
// browser, which is the whole point of the construction.
func URL(base, id string, k Key) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("invite: bad base URL: %w", err)
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/i/" + id
	u.Fragment = k.String()
	return u.String(), nil
}

// ParseURL extracts the broker base, id and key from an invitation link.
func ParseURL(s string) (base, id string, k Key, err error) {
	u, perr := url.Parse(s)
	if perr != nil {
		// Not perr itself: it quotes the link, and the link holds the key.
		return "", "", k, errors.New("invite: the link is not a valid address; copy it again, whole and on one line")
	}
	if u.Fragment == "" {
		return "", "", k, errors.New("invite: link has no key fragment; " +
			"copy the whole link including the part after '#'")
	}
	k, err = ParseKey(u.Fragment)
	if err != nil {
		return "", "", k, err
	}
	i := strings.LastIndex(u.Path, "/i/")
	if i < 0 {
		return "", "", k, errors.New("invite: link is not a catdrop invitation")
	}
	id = u.Path[i+len("/i/"):]
	if id == "" {
		return "", "", k, errors.New("invite: link has no invitation id")
	}
	u.Path, u.Fragment, u.RawQuery = u.Path[:i], "", ""
	return u.String(), id, k, nil
}

// DirectPrefix marks a direct invitation: the whole sealed payload, handed
// over by the sender instead of stored at a broker.
const DirectPrefix = "catdrop1_"

// EncodeDirect renders a payload as a direct invitation.
//
// A direct invitation carries the token and the session secret in the clear
// to whoever holds the string, exactly as an invitation URL does once the
// fragment is included. It exists so the two ends can be tested, and used,
// without standing up a broker. It is not weaker than the brokered form; it
// just has no expiry and no burn-on-read, so the sender's own lifetime is the
// only bound on it.
func EncodeDirect(p *Payload) (string, error) {
	if p.V == 0 {
		p.V = Version
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("invite: %w", err)
	}
	return DirectPrefix + b64.EncodeToString(b), nil
}

// IsDirect reports whether s looks like a direct invitation.
func IsDirect(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), DirectPrefix) }

// DecodeDirect parses a direct invitation.
func DecodeDirect(s string) (*Payload, error) {
	s = strings.TrimSpace(s)
	if !IsDirect(s) {
		return nil, errors.New("invite: not a direct invitation")
	}
	b, err := b64.DecodeString(strings.TrimPrefix(s, DirectPrefix))
	if err != nil {
		return nil, fmt.Errorf("invite: malformed direct invitation: %w", err)
	}
	var p Payload
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("invite: malformed direct invitation: %w", err)
	}
	if p.V != Version {
		return nil, fmt.Errorf("invite: invitation version %d, want %d", p.V, Version)
	}
	if p.Token == "" || p.Port == 0 {
		return nil, errors.New("invite: direct invitation is incomplete")
	}
	return &p, nil
}
