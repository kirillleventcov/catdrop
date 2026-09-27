package invite

import (
	"strings"
	"testing"
)

func TestSealOpenRoundTrip(t *testing.T) {
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	p := &Payload{
		Token:         "tcsomethingsomething",
		SessionSecret: EncodeSecret(s),
		Port:          8080,
		Hint:          "3 files, 240 MB",
		Allowlisted:   true,
	}
	c, err := Seal(k, p)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Open(k, c)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != p.Token || got.Port != p.Port || got.Hint != p.Hint || got.Allowlisted != p.Allowlisted {
		t.Errorf("round trip changed the payload: %+v", got)
	}
	gs, err := DecodeSecret(got.SessionSecret)
	if err != nil || gs != s {
		t.Errorf("session secret did not survive: %v", err)
	}
}

// TestOpenRejectsWrongKeyAndTampering is the property the broker relies on:
// holding the ciphertext without the fragment key reveals nothing, and the
// ciphertext cannot be altered undetected.
func TestOpenRejectsWrongKeyAndTampering(t *testing.T) {
	k, _ := NewKey()
	other, _ := NewKey()
	c, err := Seal(k, &Payload{Token: "tcabc", Port: 1})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Open(other, c); err == nil {
		t.Error("a wrong key opened the invitation")
	}

	tampered := append([]byte(nil), c...)
	tampered[len(tampered)-1] ^= 1
	if _, err := Open(k, tampered); err == nil {
		t.Error("a tampered ciphertext was accepted")
	}

	if _, err := Open(k, c[:5]); err == nil {
		t.Error("a truncated ciphertext was accepted")
	}
}

func TestSealRejectsOversizedPayload(t *testing.T) {
	k, _ := NewKey()
	_, err := Seal(k, &Payload{Token: "tc", Port: 1, Hint: strings.Repeat("x", MaxCiphertext)})
	if err == nil {
		t.Fatal("an oversized invitation was sealed; the broker would reject it with a worse message")
	}
	if !strings.Contains(err.Error(), "hint") {
		t.Errorf("the error should say what to shorten, got: %v", err)
	}
}

func TestURLRoundTrip(t *testing.T) {
	k, _ := NewKey()
	link, err := URL("https://catdrop.example", "abc123", k)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(link, "/i/abc123#") {
		t.Fatalf("link = %q", link)
	}

	base, id, gotKey, err := ParseURL(link)
	if err != nil {
		t.Fatal(err)
	}
	if base != "https://catdrop.example" || id != "abc123" || gotKey != k {
		t.Errorf("ParseURL = %q, %q, key-equal=%v", base, id, gotKey == k)
	}

	// A link pasted without its fragment must fail with an error that says
	// so, because that is the mistake users actually make.
	_, _, _, err = ParseURL("https://catdrop.example/i/abc123")
	if err == nil {
		t.Fatal("a link with no fragment was accepted")
	}
	if !strings.Contains(err.Error(), "#") {
		t.Errorf("the error should mention the '#' part, got: %v", err)
	}
}

func TestDirectInvitation(t *testing.T) {
	s, _ := NewSecret()
	p := &Payload{Token: "tcabc", SessionSecret: EncodeSecret(s), Port: 8080, Hint: "1 file"}

	d, err := EncodeDirect(p)
	if err != nil {
		t.Fatal(err)
	}
	if !IsDirect(d) {
		t.Fatalf("EncodeDirect produced %q, which IsDirect rejects", d)
	}
	got, err := DecodeDirect(d)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != p.Token || got.Port != p.Port || got.SessionSecret != p.SessionSecret {
		t.Errorf("round trip changed the invitation: %+v", got)
	}

	if _, err := DecodeDirect("https://catdrop.example/i/x#y"); err == nil {
		t.Error("a URL was accepted as a direct invitation")
	}
	if _, err := DecodeDirect(DirectPrefix + "!!!not-base64!!!"); err == nil {
		t.Error("malformed base64 was accepted")
	}
	if _, err := DecodeDirect(DirectPrefix + b64.EncodeToString([]byte(`{"v":1}`))); err == nil {
		t.Error("an invitation with no token was accepted")
	}

	// An invitation from before Allowlisted existed opens as not allowlisted.
	old, err := DecodeDirect(DirectPrefix + b64.EncodeToString([]byte(`{"v":1,"token":"tcabc","port":8080}`)))
	if err != nil || old.Allowlisted {
		t.Errorf("an invitation without the field: %+v, %v", old, err)
	}
}

func TestDecodeSecretValidatesLength(t *testing.T) {
	if _, err := DecodeSecret(b64.EncodeToString([]byte("short"))); err == nil {
		t.Error("a short session secret was accepted")
	}
	if _, err := DecodeSecret("!!!"); err == nil {
		t.Error("malformed base64 was accepted as a session secret")
	}
}

func TestParseKeyValidatesLength(t *testing.T) {
	if _, err := ParseKey(b64.EncodeToString(make([]byte, 16))); err == nil {
		t.Error("a 16-byte fragment key was accepted")
	}
	k, _ := NewKey()
	// A pasted fragment often keeps its leading '#'.
	got, err := ParseKey("#" + k.String())
	if err != nil || got != k {
		t.Errorf("a '#'-prefixed key failed: %v", err)
	}
}
