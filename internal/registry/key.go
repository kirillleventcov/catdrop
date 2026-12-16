package registry

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const (
	publicPrefix  = "regkey:"
	privatePrefix = "regpriv:"
)

// b64 is unpadded base64url in strict mode, so every key and signature has
// exactly one text form and two spellings of one key never compare unequal.
var b64 = base64.RawURLEncoding.Strict()

// PublicKey is a registry's ed25519 public key. A client trusts a registry
// by holding this. Its text form is "regkey:" followed by the base64url of
// the 32 key bytes.
type PublicKey [ed25519.PublicKeySize]byte

// String returns the key's text form.
func (k PublicKey) String() string { return publicPrefix + b64.EncodeToString(k[:]) }

// ParsePublicKey parses a key's text form.
func ParsePublicKey(s string) (PublicKey, error) {
	var k PublicKey
	rest, ok := strings.CutPrefix(s, publicPrefix)
	if !ok {
		return k, fmt.Errorf("registry: %q is not a registry key (want %s...)", s, publicPrefix)
	}
	b, err := b64.DecodeString(rest)
	if err != nil || len(b) != len(k) {
		return k, fmt.Errorf("registry: malformed registry key %q", s)
	}
	copy(k[:], b)
	return k, nil
}

// PrivateKey is a registry's signing key. The zero value is not a key.
//
// Its String and GoString methods print a placeholder, so a stray %v in a
// log line does not leak it. Encode returns the real text form.
type PrivateKey struct {
	k ed25519.PrivateKey
}

// GenerateKey returns a fresh signing key.
func GenerateKey() (PrivateKey, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return PrivateKey{}, fmt.Errorf("registry: generating key: %w", err)
	}
	return PrivateKey{ed25519.NewKeyFromSeed(seed)}, nil
}

// ParsePrivateKey parses the text form Encode returns.
func ParsePrivateKey(s string) (PrivateKey, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), privatePrefix)
	if !ok {
		// The input is presumably secret: never echo it.
		return PrivateKey{}, fmt.Errorf("registry: not a registry private key (want %s...)", privatePrefix)
	}
	b, err := b64.DecodeString(rest)
	if err != nil || len(b) != ed25519.SeedSize {
		return PrivateKey{}, errors.New("registry: malformed registry private key")
	}
	return PrivateKey{ed25519.NewKeyFromSeed(b)}, nil
}

// Encode returns the key's text form: "regpriv:" followed by the base64url
// of the 32-byte seed. Whoever holds it can sign lists every client of this
// registry accepts.
func (k PrivateKey) Encode() string {
	if k.k == nil {
		return ""
	}
	return privatePrefix + b64.EncodeToString(k.k.Seed())
}

// Public returns the key's public half, or the zero PublicKey for the zero
// PrivateKey.
func (k PrivateKey) Public() PublicKey {
	var p PublicKey
	if k.k != nil {
		copy(p[:], k.k.Public().(ed25519.PublicKey))
	}
	return p
}

// String prints a placeholder naming the public half, never the key.
func (k PrivateKey) String() string {
	if k.k == nil {
		return "regpriv:<none>"
	}
	return "regpriv:<secret for " + k.Public().String() + ">"
}

// GoString is String, so %#v does not print the key either.
func (k PrivateKey) GoString() string { return k.String() }

func (k PrivateKey) valid() bool { return len(k.k) == ed25519.PrivateKeySize }
