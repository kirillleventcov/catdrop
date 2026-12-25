package human

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSizeVectors checks Bytes against the vectors the desktop app and the
// browser client are checked against too.
func TestSizeVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "size-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Sizes []struct {
			Bytes uint64 `json:"bytes"`
			Text  string `json:"text"`
		} `json:"sizes"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Sizes) == 0 {
		t.Fatal("no vectors")
	}
	for _, tc := range v.Sizes {
		if got := Bytes(tc.Bytes); got != tc.Text {
			t.Errorf("Bytes(%d) = %q, want %q", tc.Bytes, got, tc.Text)
		}
	}
}

// TestBytesAtTheTop: a peer can claim any size at all, and it still has to
// come out as a size.
func TestBytesAtTheTop(t *testing.T) {
	for _, n := range []uint64{math.MaxUint64, math.MaxUint64 - 1, 1e19} {
		if got := Bytes(n); got != "17.4 EB" && got != "10 EB" {
			t.Errorf("Bytes(%d) = %q", n, got)
		}
	}
}

func TestCount(t *testing.T) {
	for n, want := range map[int]string{0: "0 files", 1: "1 file", 3: "3 files"} {
		if got := Count(n, "file"); got != want {
			t.Errorf("Count(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                                       "0 seconds",
		-time.Second:                            "0 seconds",
		time.Second:                             "1 second",
		90 * time.Second:                        "1 minute 30 seconds",
		30 * time.Minute:                        "30 minutes",
		65 * time.Minute:                        "1 hour 5 minutes",
		24 * time.Hour:                          "1 day",
		7 * 24 * time.Hour:                      "7 days",
		time.Hour + 5*time.Second:               "1 hour",
		24*time.Hour + 30*time.Minute:           "1 day",
		50*time.Hour + 10*time.Minute:           "2 days 2 hours",
		1799*time.Second + 700*time.Millisecond: "30 minutes",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%v) = %q, want %q", d, got, want)
		}
	}
}
