package registry

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// rawDoc builds a document by hand around arbitrary payload bytes, signed by
// k, to test what Verify does with payloads Sign would never produce.
func rawDoc(t *testing.T, payload []byte, k PrivateKey) []byte {
	t.Helper()
	env := envelope{
		Signed: b64.EncodeToString(payload),
		Signatures: []signature{{
			Key: k.Public().String(),
			Sig: b64.EncodeToString(ed25519.Sign(k.k, signedMessage(payload))),
		}},
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeEnv(t *testing.T, doc []byte) (envelope, []byte) {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(doc, &env); err != nil {
		t.Fatal(err)
	}
	p, err := b64.DecodeString(env.Signed)
	if err != nil {
		t.Fatal(err)
	}
	return env, p
}

func encodeEnv(t *testing.T, env envelope) []byte {
	t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSignVerifyRoundTrip(t *testing.T) {
	k := mustKey(t)
	in := testList()
	doc := mustSign(t, in, k)

	got, err := Verify(doc, []PublicKey{k.Public()}, tNow)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Nodes, in.Nodes) || got.Name != in.Name || got.V != Version ||
		!got.Issued.Equal(in.Issued) || !got.Expires.Equal(in.Expires) {
		t.Fatalf("round trip changed the list:\n got %+v\nwant %+v", got, in)
	}

	// The signature covers the context prefix: a plain signature over the
	// payload alone must not verify.
	env, payload := decodeEnv(t, doc)
	pub := k.Public()
	if ed25519.Verify(pub[:], payload, mustB64(t, env.Signatures[0].Sig)) {
		t.Error("signature verifies without the domain-separation prefix")
	}
}

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSignDefaultsAndDoesNotMutate(t *testing.T) {
	k := mustKey(t)
	in := testList()
	in.V = 0
	loc := time.FixedZone("X", 3600)
	in.Issued = in.Issued.In(loc)
	doc := mustSign(t, in, k)
	if in.V != 0 || in.Issued.Location() != loc {
		t.Error("Sign modified its argument")
	}
	_, payload := decodeEnv(t, doc)
	if !bytes.Contains(payload, []byte(`"v":1`)) || !bytes.Contains(payload, []byte(`"issued":"2026-12-01T00:00:00Z"`)) {
		t.Errorf("payload not normalised: %s", payload)
	}
}

func TestSignRejects(t *testing.T) {
	k := mustKey(t)
	bad := testList()
	bad.Nodes[0].Relay = "https://x.example"
	if _, err := Sign(bad, k); !errors.Is(err, ErrInvalid) {
		t.Errorf("invalid list: %v", err)
	}
	if _, err := Sign(testList()); err == nil {
		t.Error("signed with no key")
	}
	if _, err := Sign(testList(), PrivateKey{}); err == nil {
		t.Error("signed with the zero key")
	}
	if _, err := Sign(testList(), k, k); err == nil {
		t.Error("signed twice with one key")
	}
	if _, err := Sign(nil, k); err == nil {
		t.Error("signed a nil list")
	}
}

func TestVerifyRejectsTampering(t *testing.T) {
	k := mustKey(t)
	trusted := []PublicKey{k.Public()}
	doc := mustSign(t, testList(), k)
	env, payload := decodeEnv(t, doc)

	t.Run("payload", func(t *testing.T) {
		p := bytes.Replace(payload, []byte("derp.alpha.example"), []byte("derp.evil0.example"), 1)
		if bytes.Equal(p, payload) {
			t.Fatal("test did not change the payload")
		}
		e := env
		e.Signed = b64.EncodeToString(p)
		_, err := Verify(encodeEnv(t, e), trusted, tNow)
		if !errors.Is(err, ErrSignature) || !strings.Contains(err.Error(), "does not verify") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("signature", func(t *testing.T) {
		sig := mustB64(t, env.Signatures[0].Sig)
		sig[10] ^= 1
		e := env
		e.Signatures = []signature{{Key: env.Signatures[0].Key, Sig: b64.EncodeToString(sig)}}
		if _, err := Verify(encodeEnv(t, e), trusted, tNow); !errors.Is(err, ErrSignature) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("truncated signature", func(t *testing.T) {
		e := env
		e.Signatures = []signature{{Key: env.Signatures[0].Key, Sig: env.Signatures[0].Sig[:20]}}
		if _, err := Verify(encodeEnv(t, e), trusted, tNow); !errors.Is(err, ErrSignature) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("signature relabelled to a trusted key", func(t *testing.T) {
		other := mustKey(t)
		d := mustSign(t, testList(), other)
		e, _ := decodeEnv(t, d)
		e.Signatures[0].Key = k.Public().String()
		if _, err := Verify(encodeEnv(t, e), trusted, tNow); !errors.Is(err, ErrSignature) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("wrong key", func(t *testing.T) {
		other := mustKey(t)
		_, err := Verify(doc, []PublicKey{other.Public()}, tNow)
		if !errors.Is(err, ErrSignature) || !strings.Contains(err.Error(), "none by a key this client trusts") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no trusted keys", func(t *testing.T) {
		if _, err := Verify(doc, nil, tNow); err == nil {
			t.Fatal("verified with no trusted keys")
		}
	})
}

func TestRotation(t *testing.T) {
	oldK, newK, stranger := mustKey(t), mustKey(t), mustKey(t)

	both := mustSign(t, testList(), oldK, newK)
	for name, keys := range map[string][]PublicKey{
		"old only":         {oldK.Public()},
		"new only":         {newK.Public()},
		"both":             {oldK.Public(), newK.Public()},
		"stranger and new": {stranger.Public(), newK.Public()},
	} {
		if _, err := Verify(both, keys, tNow); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := Verify(both, []PublicKey{stranger.Public()}, tNow); !errors.Is(err, ErrSignature) {
		t.Errorf("stranger: %v", err)
	}

	// AddSignature: a document signed by the old key gains the new one,
	// over the same payload bytes.
	single := mustSign(t, testList(), oldK)
	added, err := AddSignature(single, newK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(added, []PublicKey{newK.Public()}, tNow); err != nil {
		t.Errorf("new key after AddSignature: %v", err)
	}
	if _, err := Verify(added, []PublicKey{oldK.Public()}, tNow); err != nil {
		t.Errorf("old key after AddSignature: %v", err)
	}
	e1, p1 := decodeEnv(t, single)
	e2, p2 := decodeEnv(t, added)
	if !bytes.Equal(p1, p2) || len(e2.Signatures) != 2 || e2.Signatures[0] != e1.Signatures[0] {
		t.Error("AddSignature changed the payload or the existing signature")
	}
	if _, err := AddSignature(added, newK); err == nil {
		t.Error("AddSignature signed twice with one key")
	}
	if _, err := AddSignature(added, PrivateKey{}); err == nil {
		t.Error("AddSignature accepted the zero key")
	}

	// A bad signature by one trusted key does not sink a good one by
	// another: the payload is still vouched for.
	e, _ := decodeEnv(t, both)
	sig := mustB64(t, e.Signatures[0].Sig)
	sig[0] ^= 1
	e.Signatures[0].Sig = b64.EncodeToString(sig)
	if _, err := Verify(encodeEnv(t, e), []PublicKey{oldK.Public(), newK.Public()}, tNow); err != nil {
		t.Errorf("good signature beside a bad one: %v", err)
	}
	if _, err := Verify(encodeEnv(t, e), []PublicKey{oldK.Public()}, tNow); !errors.Is(err, ErrSignature) {
		t.Errorf("only the bad one trusted: %v", err)
	}

	// An entry with a key type this build does not know is skipped.
	e, _ = decodeEnv(t, single)
	e.Signatures = append([]signature{{Key: "regkey2:whatever", Sig: "AAAA"}}, e.Signatures...)
	if _, err := Verify(encodeEnv(t, e), []PublicKey{oldK.Public()}, tNow); err != nil {
		t.Errorf("unknown key type beside a good signature: %v", err)
	}
}

func TestVerifyTime(t *testing.T) {
	k := mustKey(t)
	trusted := []PublicKey{k.Public()}
	doc := mustSign(t, testList(), k)

	tests := []struct {
		name string
		now  time.Time
		want error
	}{
		{"current", tNow, nil},
		{"at issue", tIssued, nil},
		{"exactly at expiry", tExpires, nil},
		{"just expired", tExpires.Add(time.Second), ErrExpired},
		{"long expired", tExpires.AddDate(1, 0, 0), ErrExpired},
		{"clock a little slow", tIssued.Add(-23 * time.Hour), nil},
		{"issued too far ahead", tIssued.Add(-MaxClockSkew - time.Second), ErrNotYetValid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := Verify(doc, trusted, tt.now)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if (err == nil) != (l != nil) {
				t.Fatalf("list %v with error %v", l, err)
			}
		})
	}
	if !errors.Is(ErrExpired, ErrExpired) || errors.Is(ErrExpired, ErrNotYetValid) {
		t.Fatal("sentinels are not distinct")
	}
}

func TestVerifyMalformed(t *testing.T) {
	k := mustKey(t)
	trusted := []PublicKey{k.Public()}
	good := mustSign(t, testList(), k)
	_, payload := decodeEnv(t, good)

	wantPayloadErr := func(t *testing.T, p []byte, want error, msg string) {
		t.Helper()
		_, err := Verify(rawDoc(t, p, k), trusted, tNow)
		if !errors.Is(err, want) || !strings.Contains(err.Error(), msg) {
			t.Fatalf("got %v, want %v mentioning %q", err, want, msg)
		}
	}

	t.Run("signed payload with invalid node", func(t *testing.T) {
		p := bytes.Replace(payload, []byte(`"derp.alpha.example"`), []byte(`"https://derp.alpha.example"`), 1)
		wantPayloadErr(t, p, ErrInvalid, "relay")
	})
	t.Run("signed payload with control character", func(t *testing.T) {
		p := bytes.Replace(payload, []byte(`"Alice"`), []byte(`"Al\u001bice"`), 1)
		wantPayloadErr(t, p, ErrInvalid, "non-printable")
	})
	t.Run("unknown version", func(t *testing.T) {
		p := bytes.Replace(payload, []byte(`"v":1`), []byte(`"v":2,"newfield":true`), 1)
		wantPayloadErr(t, p, ErrVersion, "version 2")
	})
	t.Run("unknown field", func(t *testing.T) {
		p := bytes.Replace(payload, []byte(`"v":1`), []byte(`"v":1,"extra":1`), 1)
		wantPayloadErr(t, p, ErrInvalid, "unknown field")
	})
	t.Run("unknown node field", func(t *testing.T) {
		p := bytes.Replace(payload, []byte(`"name":"alpha"`), []byte(`"name":"alpha","disabled":true`), 1)
		wantPayloadErr(t, p, ErrInvalid, "unknown field")
	})
	t.Run("duplicate key", func(t *testing.T) {
		p := bytes.Replace(payload, []byte(`"relay":"derp.alpha.example"`),
			[]byte(`"relay":"derp.alpha.example","relay":"derp.evil.example"`), 1)
		wantPayloadErr(t, p, ErrInvalid, "appears twice")
	})
	t.Run("duplicate key differing in case", func(t *testing.T) {
		p := bytes.Replace(payload, []byte(`"relay":"derp.alpha.example"`),
			[]byte(`"relay":"derp.alpha.example","RELAY":"derp.evil.example"`), 1)
		wantPayloadErr(t, p, ErrInvalid, "appears twice")
	})
	t.Run("trailing data", func(t *testing.T) {
		// Caught by the version pre-read, before decodeStrict sees it.
		wantPayloadErr(t, append(append([]byte{}, payload...), []byte(` {}`)...), ErrInvalid, "")
	})
	t.Run("not JSON", func(t *testing.T) {
		wantPayloadErr(t, []byte("hello"), ErrInvalid, "")
	})

	badDocs := map[string][]byte{
		"empty":                  nil,
		"not JSON":               []byte("nope"),
		"array":                  []byte("[]"),
		"no signatures":          []byte(`{"signed":"e30","signatures":[]}`),
		"null signatures":        []byte(`{"signed":"e30","signatures":null}`),
		"empty payload":          encodeEnv(t, envelope{Signed: "", Signatures: []signature{{Key: k.Public().String(), Sig: "AA"}}}),
		"padded payload":         encodeEnv(t, envelope{Signed: "e30=", Signatures: []signature{{Key: k.Public().String(), Sig: "AA"}}}),
		"unknown envelope field": bytes.Replace(good, []byte(`"signed"`), []byte(`"x":1,"signed"`), 1),
		"duplicate signed":       bytes.Replace(good, []byte(`"signed"`), []byte(`"signed":"e30","signed"`), 1),
		"trailing garbage":       append(append([]byte{}, good...), "garbage"...),
		"two documents":          append(append([]byte{}, good...), good...),
	}
	many := envelope{Signed: "e30"}
	for range maxSignatures + 1 {
		many.Signatures = append(many.Signatures, signature{Key: k.Public().String(), Sig: "AA"})
	}
	badDocs["too many signatures"] = encodeEnv(t, many)
	for name, d := range badDocs {
		if _, err := Verify(d, trusted, tNow); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	t.Run("oversize", func(t *testing.T) {
		big := append(append([]byte{}, good...), bytes.Repeat([]byte(" "), MaxDocSize)...)
		if _, err := Verify(big, trusted, tNow); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("whitespace is fine", func(t *testing.T) {
		d := append([]byte("\n  "), good...)
		if _, err := Verify(d, trusted, tNow); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSignRefusesOversize(t *testing.T) {
	l := testList()
	l.Nodes = nil
	for i := range MaxNodes {
		// Long operator strings make 4096 nodes exceed 1 MiB once base64'd.
		l.Nodes = append(l.Nodes, Node{
			Name:     "n" + strings.Repeat("x", 20) + strconv.Itoa(i),
			Operator: strings.Repeat("o", 64),
			Relay:    "relay-" + strings.Repeat("r", 40) + strconv.Itoa(i) + ".example",
			Broker:   "https://broker-" + strings.Repeat("b", 40) + ".example",
		})
	}
	if _, err := Sign(l, mustKey(t)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestDecodeStrict(t *testing.T) {
	type obj struct {
		A int `json:"a"`
		B struct {
			C []int `json:"c"`
		} `json:"b"`
	}
	ok := []string{
		`{"a":1,"b":{"c":[1,2]}}`,
		`{"a":1,"b":{"c":[]}} `,
		`{"b":{"c":null},"a":2}`,
	}
	for _, s := range ok {
		var v obj
		if err := decodeStrict([]byte(s), &v); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	bad := map[string]string{
		`{"a":1,"a":2}`:                "appears twice",
		`{"a":1,"A":2}`:                "appears twice",
		`{"a":1,"b":{"c":[],"c":[]}}`:  "appears twice",
		`{"a":1,"b":{"c":[1]},"b":{}}`: "appears twice",
		`{"a":1} {"a":2}`:              "trailing",
		`{"a":1} x`:                    "",
		`{"a":1,"z":2}`:                "unknown field",
		`{"a":1`:                       "",
	}
	for s, msg := range bad {
		var v obj
		err := decodeStrict([]byte(s), &v)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%s: got %v, want an error mentioning %q", s, err, msg)
		}
	}
	// Keys in sibling objects of an array are independent.
	var arr []map[string]int
	if err := decodeStrict([]byte(`[{"a":1},{"a":2}]`), &arr); err != nil {
		t.Errorf("sibling objects: %v", err)
	}
	// The Kelvin sign folds to k, as encoding/json matches it.
	if foldKey("K") != foldKey("k") || foldKey("K") != foldKey("k") || foldKey("a") == foldKey("b") {
		t.Error("foldKey does not fold like strings.EqualFold")
	}
}
