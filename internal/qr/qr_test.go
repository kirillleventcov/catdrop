package qr

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// filler is n characters of the kind invitations are made of.
func filler(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_#:/."
	var b strings.Builder
	for i := range n {
		b.WriteByte(chars[(i*i+7*i+n)%len(chars)])
	}
	return b.String()
}

// every calls f with a code filled to the brim in every version and level.
func every(t *testing.T, f func(name, text string, c *Code)) {
	t.Helper()
	for _, level := range []Level{Low, Medium} {
		for v := 1; v <= 40; v++ {
			text := filler((8*dataWords(v, level) - headerBits(v)) / 8)
			c, err := Encode(text, level)
			if err != nil {
				t.Fatalf("version %d: %v", v, err)
			}
			if c.version != v {
				t.Fatalf("%d bytes went into version %d, want %d", len(text), c.version, v)
			}
			f(fmt.Sprintf("version %d, level %d", v, level), text, c)
		}
	}
}

// TestUnchanged pins the codes of every version and level. TestReads showed
// a reader reads exactly these; this notices when they stop being these on a
// machine that has none.
func TestUnchanged(t *testing.T) {
	const want = "51c5519b9d694b15aa23046cb549abf8d920dc43e030691b561ddf1752d0c99d"
	sum := sha256.New()
	every(t, func(_, _ string, c *Code) {
		for _, row := range c.Rows() {
			fmt.Fprintln(sum, row)
		}
	})
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		t.Errorf("the codes changed: %s\nRun this test where zbarimg is installed, and record the new sum only if TestReads passes.", got)
	}
}

// TestReads has another program read every version and level back.
func TestReads(t *testing.T) {
	zbar, err := exec.LookPath("zbarimg")
	if err != nil {
		t.Skip("zbarimg is not installed")
	}
	if testing.Short() {
		t.Skip("runs a reader 80 times")
	}
	dir := t.TempDir()
	every(t, func(name, text string, c *Code) {
		const scale = 4
		side := c.Width() * scale
		img := fmt.Appendf(nil, "P5 %d %d 255\n", side, side)
		for y := range side {
			for x := range side {
				v := byte(255)
				if c.Dark(x/scale-Quiet, y/scale-Quiet) {
					v = 0
				}
				img = append(img, v)
			}
		}
		file := filepath.Join(dir, "code.pgm")
		if err := os.WriteFile(file, img, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(zbar, "-q", "--raw", "-Sdisable", "-Sqrcode.enable", file).Output()
		if err != nil || strings.TrimSuffix(string(out), "\n") != text {
			t.Errorf("%s: read as %.40q (%v), want %.40q", name, out, err, text)
		}
	})
}

func TestTooLong(t *testing.T) {
	if _, err := Encode(filler(2953), Low); err != nil {
		t.Errorf("the most a code can hold: %v", err)
	}
	if _, err := Encode(filler(2954), Low); !errors.Is(err, ErrTooLong) {
		t.Errorf("one more than a code can hold: %v", err)
	}
}

// TestTerminal: every line is as wide as Width says, the colours are set and
// put back on each, and what is drawn is the code.
func TestTerminal(t *testing.T) {
	c, err := Encode("https://node.example/i/abcdefgh#0123456789", Low)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(c.Terminal(), "\n"), "\n")
	if want := (c.Width() + 1) / 2; len(lines) != want {
		t.Fatalf("%d lines, want %d", len(lines), want)
	}
	for i, line := range lines {
		body, ok := strings.CutPrefix(line, "\x1b[38;5;16;48;5;231m")
		body, ok2 := strings.CutSuffix(body, "\x1b[0m")
		cells := []rune(body)
		if !ok || !ok2 || len(cells) != c.Width() {
			t.Fatalf("line %d is %q", i, line)
		}
		for x, cell := range cells {
			top, bottom := cell == '█' || cell == '▀', cell == '█' || cell == '▄'
			y := 2*i - Quiet
			if top != c.Dark(x-Quiet, y) || bottom != c.Dark(x-Quiet, y+1) {
				t.Fatalf("line %d, column %d is %q", i, x, cell)
			}
		}
	}
}
