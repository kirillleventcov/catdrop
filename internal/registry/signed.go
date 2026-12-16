package registry

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// signContext is prepended to the payload before signing, so a registry
// key's signature can never be replayed as a signature over anything else
// that key might one day sign, and vice versa.
const signContext = "catdrop registry v1\n"

// maxSignatures caps the signatures on one document. Rotation needs two;
// the cap only bounds the work a hostile document can cause.
const maxSignatures = 16

var (
	// ErrSignature means no signature on the document verifies under a key
	// the client trusts: the document is forged, altered, or from another
	// registry.
	ErrSignature = errors.New("registry: no valid signature from a trusted key")

	// ErrExpired means the list's Expires time has passed. The registry has
	// to publish a fresh one.
	ErrExpired = errors.New("registry: the node list has expired")

	// ErrNotYetValid means the list says it was issued more than
	// MaxClockSkew after the time the client was given, so either the list
	// or this machine's clock is wrong.
	ErrNotYetValid = errors.New("registry: the node list is not valid yet")

	// ErrTooLarge means a document exceeds MaxDocSize.
	ErrTooLarge = errors.New("registry: document is larger than 1 MiB")
)

// envelope is the document on the wire. Signed holds the payload exactly as
// it was signed: verifying those bytes, rather than a re-serialisation of
// the parsed list, leaves no room for two encoders to disagree on what was
// signed.
type envelope struct {
	Signed     string      `json:"signed"`
	Signatures []signature `json:"signatures"`
}

type signature struct {
	Key string `json:"key"` // the signer's PublicKey text form
	Sig string `json:"sig"` // base64url ed25519 signature over signContext || payload
}

func signedMessage(payload []byte) []byte {
	return append([]byte(signContext), payload...)
}

// Sign validates list and returns a document carrying one signature by each
// of priv. A list with V 0 is signed as Version. Times are written in UTC.
// list itself is not modified.
//
// Signing with an old and a new key at once is how a registry rotates: a
// client trusting either accepts the document. See AddSignature for adding a
// key to a document that is already signed.
func Sign(list *List, priv ...PrivateKey) ([]byte, error) {
	if list == nil {
		return nil, errors.New("registry: no list to sign")
	}
	if len(priv) == 0 {
		return nil, errors.New("registry: no signing key")
	}
	if len(priv) > maxSignatures {
		return nil, fmt.Errorf("registry: %d signing keys, the cap is %d", len(priv), maxSignatures)
	}
	l := *list
	if l.V == 0 {
		l.V = Version
	}
	l.Issued, l.Expires = l.Issued.UTC(), l.Expires.UTC()
	if err := l.Validate(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(&l)
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	// Never publish what Verify would refuse, whatever json.Marshal did.
	if _, err := parseList(payload); err != nil {
		return nil, err
	}
	env := envelope{Signed: b64.EncodeToString(payload)}
	seen := make(map[PublicKey]bool, len(priv))
	msg := signedMessage(payload)
	for _, k := range priv {
		if !k.valid() {
			return nil, errors.New("registry: signing key is empty")
		}
		pub := k.Public()
		if seen[pub] {
			return nil, fmt.Errorf("registry: key %s is given twice", pub)
		}
		seen[pub] = true
		env.Signatures = append(env.Signatures, signature{
			Key: pub.String(),
			Sig: b64.EncodeToString(ed25519.Sign(k.k, msg)),
		})
	}
	return marshalEnvelope(&env)
}

// AddSignature returns doc with one more signature, by priv, over the same
// payload bytes. A registry rotating to a new key adds the new key's
// signature to its current document (or signs the next one with both) and
// keeps doing so until its clients trust the new key.
//
// It does not check the existing signatures, which it has no trusted keys
// to check against, but it does refuse a payload that is not a valid list.
func AddSignature(doc []byte, priv PrivateKey) ([]byte, error) {
	if !priv.valid() {
		return nil, errors.New("registry: signing key is empty")
	}
	env, payload, err := parseEnvelope(doc)
	if err != nil {
		return nil, err
	}
	if _, err := parseList(payload); err != nil {
		return nil, err
	}
	pub := priv.Public().String()
	for _, s := range env.Signatures {
		if s.Key == pub {
			return nil, fmt.Errorf("registry: the document is already signed by %s", pub)
		}
	}
	if len(env.Signatures) >= maxSignatures {
		return nil, fmt.Errorf("registry: the document already has %d signatures, the cap", maxSignatures)
	}
	env.Signatures = append(env.Signatures, signature{
		Key: pub,
		Sig: b64.EncodeToString(ed25519.Sign(priv.k, signedMessage(payload))),
	})
	return marshalEnvelope(env)
}

// Verify checks that doc is signed by at least one of trusted, that its
// payload is a valid list, and that the list is current at now. Signatures by
// keys not in trusted are ignored, which is what lets a registry sign with
// an old and a new key during a rotation.
//
// The errors to test for with errors.Is are ErrSignature, ErrExpired,
// ErrNotYetValid, ErrVersion, ErrInvalid and ErrTooLarge.
func Verify(doc []byte, trusted []PublicKey, now time.Time) (*List, error) {
	l, err := verifySignature(doc, trusted)
	if err != nil {
		return nil, err
	}
	if err := checkTime(l, now); err != nil {
		return nil, err
	}
	return l, nil
}

// verifySignature is Verify without the time checks. The cache uses it to
// learn the Issued time of a stored copy that may since have expired.
func verifySignature(doc []byte, trusted []PublicKey) (*List, error) {
	if len(trusted) == 0 {
		return nil, errors.New("registry: no trusted registry key given")
	}
	env, payload, err := parseEnvelope(doc)
	if err != nil {
		return nil, err
	}
	if err := checkSignatures(env, payload, trusted); err != nil {
		return nil, err
	}
	return parseList(payload)
}

func checkSignatures(env *envelope, payload []byte, trusted []PublicKey) error {
	msg := signedMessage(payload)
	var bad []string
	for _, s := range env.Signatures {
		// An entry whose key this build cannot parse is skipped rather than
		// refused, so a future key type can be added beside an ed25519 one
		// without breaking clients that only know ed25519.
		k, err := ParsePublicKey(s.Key)
		if err != nil || !isTrusted(k, trusted) {
			continue
		}
		sig, err := b64.DecodeString(s.Sig)
		if err == nil && len(sig) == ed25519.SignatureSize && ed25519.Verify(k[:], msg, sig) {
			return nil
		}
		bad = append(bad, k.String())
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: the signature by %s does not verify; the document was altered or corrupted",
			ErrSignature, bad[0])
	}
	return fmt.Errorf("%w: it carries %d signature(s), none by a key this client trusts",
		ErrSignature, len(env.Signatures))
}

func isTrusted(k PublicKey, trusted []PublicKey) bool {
	for _, t := range trusted {
		if t == k {
			return true
		}
	}
	return false
}

func checkTime(l *List, now time.Time) error {
	if l.Issued.After(now.Add(MaxClockSkew)) {
		return fmt.Errorf("%w: it was issued at %s, check this machine's clock",
			ErrNotYetValid, l.Issued.UTC().Format(time.RFC3339))
	}
	if now.After(l.Expires) {
		return fmt.Errorf("%w: it expired at %s", ErrExpired, l.Expires.UTC().Format(time.RFC3339))
	}
	return nil
}

func parseEnvelope(doc []byte) (*envelope, []byte, error) {
	if len(doc) > MaxDocSize {
		return nil, nil, ErrTooLarge
	}
	var env envelope
	if err := decodeStrict(doc, &env); err != nil {
		return nil, nil, fmt.Errorf("registry: malformed document: %w", err)
	}
	if len(env.Signatures) == 0 {
		return nil, nil, errors.New("registry: malformed document: no signatures")
	}
	if len(env.Signatures) > maxSignatures {
		return nil, nil, fmt.Errorf("registry: malformed document: %d signatures, the cap is %d",
			len(env.Signatures), maxSignatures)
	}
	payload, err := b64.DecodeString(env.Signed)
	if err != nil || len(payload) == 0 {
		return nil, nil, errors.New("registry: malformed document: bad signed payload")
	}
	return &env, payload, nil
}

func marshalEnvelope(env *envelope) ([]byte, error) {
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	b = append(b, '\n')
	if len(b) > MaxDocSize {
		return nil, ErrTooLarge
	}
	return b, nil
}

// parseList decodes and validates a signed payload.
func parseList(payload []byte) (*List, error) {
	// Read the version on its own first, so a list from a newer format
	// fails with "unsupported version" rather than with whatever field the
	// strict decode below would trip on.
	var hdr struct {
		V int `json:"v"`
	}
	if err := json.Unmarshal(payload, &hdr); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if hdr.V != Version {
		return nil, fmt.Errorf("%w: version %d, this build reads %d", ErrVersion, hdr.V, Version)
	}
	var l List
	if err := decodeStrict(payload, &l); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	return &l, nil
}

// decodeStrict decodes exactly one JSON value into v, refusing unknown
// fields, trailing data, and an object that names one key twice.
//
// encoding/json would otherwise keep the last of two duplicate keys, and
// match keys without regard to case, so {"relay":"a","Relay":"b"} would
// silently mean b. A signer's tool or a human reviewing the file could read
// it as a. Refusing duplicates (compared the way encoding/json matches
// them) leaves the bytes one meaning.
func decodeStrict(b []byte, v any) error {
	if err := checkDuplicateKeys(b); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data after the JSON value")
	}
	return nil
}

func checkDuplicateKeys(b []byte) error {
	type frame struct {
		obj       bool
		expectKey bool
		keys      map[string]bool
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var stack []*frame
	valueDone := func() {
		if n := len(stack); n > 0 && stack[n-1].obj {
			stack[n-1].expectKey = true
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if n := len(stack); n > 0 && stack[n-1].obj && stack[n-1].expectKey {
			top := stack[n-1]
			if d, ok := tok.(json.Delim); ok && d == '}' {
				stack = stack[:n-1]
				valueDone()
				continue
			}
			key, _ := tok.(string)
			k := foldKey(key)
			if top.keys[k] {
				return fmt.Errorf("key %q appears twice in one object", key)
			}
			top.keys[k] = true
			top.expectKey = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &frame{obj: true, expectKey: true, keys: map[string]bool{}})
		case json.Delim('['):
			stack = append(stack, &frame{})
		case json.Delim(']'):
			stack = stack[:len(stack)-1]
			valueDone()
		default:
			valueDone()
		}
	}
}
