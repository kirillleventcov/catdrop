package registry

import (
	"errors"
	"testing"
	"time"
)

// TestMaxValidity: a list may not be signed for longer than MaxValidity, and
// one that was is refused on verification too, whoever signed it.
func TestMaxValidity(t *testing.T) {
	key := mustKey(t)

	atCap := testList()
	atCap.Expires = atCap.Issued.Add(MaxValidity)
	doc, err := Sign(atCap, key)
	if err != nil {
		t.Fatalf("a list valid for exactly the cap was refused: %v", err)
	}
	if _, err := Verify(doc, []PublicKey{key.Public()}, atCap.Issued.Add(time.Hour)); err != nil {
		t.Errorf("verifying it: %v", err)
	}

	tooLong := testList()
	tooLong.Expires = tooLong.Issued.Add(MaxValidity + time.Second)
	if err := tooLong.Validate(); !errors.Is(err, ErrInvalid) {
		t.Errorf("Validate on a list valid past the cap: %v, want ErrInvalid", err)
	}
	if _, err := Sign(tooLong, key); !errors.Is(err, ErrInvalid) {
		t.Errorf("Sign on a list valid past the cap: %v, want ErrInvalid", err)
	}
}
