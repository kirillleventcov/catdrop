package registry

import (
	"fmt"
	"strings"
	"testing"
)

func TestKeyTextRoundTrip(t *testing.T) {
	k := mustKey(t)
	pub := k.Public()
	if pub == (PublicKey{}) {
		t.Fatal("public key is zero")
	}

	s := pub.String()
	if !strings.HasPrefix(s, "regkey:") {
		t.Fatalf("public text %q lacks prefix", s)
	}
	got, err := ParsePublicKey(s)
	if err != nil || got != pub {
		t.Fatalf("ParsePublicKey(%q) = %v, %v", s, got, err)
	}

	enc := k.Encode()
	if !strings.HasPrefix(enc, "regpriv:") {
		t.Fatalf("private text %q lacks prefix", enc)
	}
	k2, err := ParsePrivateKey(enc)
	if err != nil {
		t.Fatal(err)
	}
	if k2.Public() != pub || k2.Encode() != enc {
		t.Fatal("private key did not round-trip")
	}
}

func TestPrivateKeyDoesNotPrint(t *testing.T) {
	k := mustKey(t)
	seed := strings.TrimPrefix(k.Encode(), "regpriv:")
	for _, verb := range []string{"%v", "%s", "%+v", "%#v", "%x", "%q"} {
		if out := fmt.Sprintf(verb, k); strings.Contains(out, seed) {
			t.Errorf("%s leaks the key: %s", verb, out)
		}
	}
	if (PrivateKey{}).Encode() != "" {
		t.Error("zero key encodes to something")
	}
}

func TestParseKeyRejects(t *testing.T) {
	k := mustKey(t)
	pubB64 := strings.TrimPrefix(k.Public().String(), "regkey:")
	privB64 := strings.TrimPrefix(k.Encode(), "regpriv:")
	for _, s := range []string{
		"",
		pubB64,                             // no prefix
		"REGKEY:" + pubB64,                 // wrong case prefix
		"regpriv:" + pubB64,                // wrong prefix
		"regkey:" + pubB64[:len(pubB64)-1], // short
		"regkey:" + pubB64 + "AA",          // long
		"regkey:" + pubB64 + "=",           // padded
		"regkey:" + strings.Replace(pubB64, pubB64[:1], "+", 1), // std alphabet char
	} {
		if _, err := ParsePublicKey(s); err == nil {
			t.Errorf("ParsePublicKey(%q) accepted", s)
		}
	}
	// A non-canonical spelling of the same key: 32 bytes take 43 base64
	// characters, and the last one's two low bits are spare. Setting one
	// gives text that lenient decoders read as the same key.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	v := strings.IndexByte(alphabet, pubB64[len(pubB64)-1])
	alt := pubB64[:len(pubB64)-1] + string(alphabet[v|1])
	if _, err := ParsePublicKey("regkey:" + alt); err == nil {
		t.Errorf("ParsePublicKey accepted a non-canonical spelling")
	}

	for _, s := range []string{"", privB64, "regkey:" + privB64, "regpriv:" + privB64 + "AA", "regpriv:!!"} {
		_, err := ParsePrivateKey(s)
		if err == nil {
			t.Errorf("ParsePrivateKey accepted %q", s)
			continue
		}
		if privB64 != "" && strings.Contains(err.Error(), privB64) {
			t.Errorf("ParsePrivateKey error echoes the secret: %v", err)
		}
	}
}
