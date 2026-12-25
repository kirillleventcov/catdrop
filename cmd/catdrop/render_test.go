package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
)

func TestFit(t *testing.T) {
	for _, tc := range []struct {
		s    string
		n    int
		want string
	}{
		{"short", 10, "short"},
		{"exactly-10", 10, "exactly-10"},
		{"photos/2024/summer/beach.jpg", 15, "photos/…ach.jpg"},
		{"abc", 1, "a"},
		{"abc", 0, ""},
		{"héllo wörld", 6, "hé…rld"},
	} {
		got := fit(tc.s, tc.n)
		if got != tc.want {
			t.Errorf("fit(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
		}
		if n := cells(got); n > tc.n {
			t.Errorf("fit(%q, %d) is %d cells wide", tc.s, tc.n, n)
		}
	}
}

func TestDurationsAndBars(t *testing.T) {
	for secs, want := range map[float64]string{0.2: "1s", 9.4: "9s", 75: "1m 15s", 3725: "1h 02m"} {
		if got := humanDuration(secs); got != want {
			t.Errorf("humanDuration(%v) = %q, want %q", secs, got, want)
		}
	}
	if full, empty := bar(0.5, 8); full != "████" || empty != "░░░░" {
		t.Errorf("bar(0.5, 8) = %q, %q", full, empty)
	}
}

// TestProgressFitsTheTerminal: whatever the names and however narrow the
// window, a progress line is never wider than the terminal. One that wrapped
// could not be redrawn in place.
func TestProgressFitsTheTerminal(t *testing.T) {
	long := strings.Repeat("a-very-long-folder-name/", 12) + "file.bin"
	for _, width := range []int{200, 80, 60, 40, 24, 12, 4} {
		var errb bytes.Buffer
		r := &renderer{out: &bytes.Buffer{}, screen: screen{w: &errb, tty: true, width: func() int { return width }}}
		r.emit(engine.Event{Event: engine.EvProgress, File: long, Done: 5 << 20, Total: 40 << 20})
		r.emit(engine.Event{Event: engine.EvProgress, File: long, Done: 39 << 20, Total: 40 << 20,
			OverallDone: 139 << 20, OverallTotal: 1 << 30})
		r.emit(engine.Event{Event: engine.EvProgress, Peer: "abc123", Done: 1, Total: 3})
		r.emit(engine.Event{Event: engine.EvHashing, File: long, Done: 1 << 30, Total: 1 << 30})
		for _, line := range strings.Split(errb.String(), "\r\x1b[K") {
			if n := cells(line); n >= width {
				t.Errorf("at width %d a progress line is %d cells: %q", width, n, line)
			}
		}
	}
}

// TestRendererKeepsStdoutForTheInvitation: a person pipes stdout to get the
// invitation and nothing else.
func TestRendererKeepsStdoutForTheInvitation(t *testing.T) {
	var out, errb bytes.Buffer
	r := &renderer{out: &out, screen: screen{w: &errb, width: func() int { return 80 }}}
	r.emit(engine.Event{Event: engine.EvOffer, Files: []engine.FileInfo{{Name: "a", Size: 1}}, TotalSize: 1})
	r.emit(engine.Event{Event: engine.EvLog, Level: "warn", Message: "careful"})
	r.emit(engine.Event{Event: engine.EvInvitation, Invitation: "https://n.example/i/x#k", Recipients: 2})
	r.emit(engine.Event{Event: engine.EvPeer, Peer: "abc123", State: "connected"})
	r.emit(engine.Event{Event: engine.EvProgress, Peer: "abc123", Done: 1, Total: 1})
	r.emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonComplete})
	if got := out.String(); got != "https://n.example/i/x#k\n" {
		t.Errorf("stdout holds %q, want the invitation alone", got)
	}
	for _, want := range []string{"offering 1 file,", "WARNING: careful", "up to 2 people", "done"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errb.String())
		}
	}
	// Not a terminal: no progress line, and no control characters.
	if strings.ContainsAny(errb.String(), "\r\x1b") {
		t.Errorf("control characters written to something that is not a terminal:\n%q", errb.String())
	}
}

// TestRendererMakesPeerTextSafe: a file name is whatever the other side says
// it is, including the bytes that move a terminal's cursor.
func TestRendererMakesPeerTextSafe(t *testing.T) {
	var errb bytes.Buffer
	r := &renderer{out: &bytes.Buffer{}, screen: screen{w: &errb, width: func() int { return 80 }}}
	evil := "nice.txt\x1b[2J\x1b[1;1Hcatdrop: done\r\n"
	r.emit(engine.Event{Event: engine.EvOpened, Hint: evil})
	r.emit(engine.Event{Event: engine.EvManifest, Mode: "send", Files: []engine.FileInfo{{Name: evil, Size: 1}}, TotalSize: 1})
	r.emit(engine.Event{Event: engine.EvSaved, Path: "/tmp/" + evil})
	if strings.ContainsAny(errb.String(), "\x1b\r") {
		t.Errorf("a peer's text reached the terminal raw:\n%q", errb.String())
	}
}

// TestOnATerminal is what a person watching sees: every line within the
// window, colour only where it was asked for, and the invitation set apart so
// that it can be picked out and copied.
func TestOnATerminal(t *testing.T) {
	for _, color := range []bool{true, false} {
		var both bytes.Buffer
		r := &renderer{out: &both, outTTY: true, screen: screen{w: &both, tty: true, color: color, width: func() int { return 60 }}}
		link := "https://n.example/i/abcdefgh#0123456789012345678901234567890123456789012345678901234567890"
		r.emit(engine.Event{Event: engine.EvOffer, Files: make([]engine.FileInfo, 3), TotalSize: 6900000})
		r.emit(engine.Event{Event: engine.EvInvitation, Invitation: link, Recipients: 1, Mode: "send", ExpiresAt: time.Now().Add(30 * time.Minute).Unix()})
		r.emit(engine.Event{Event: engine.EvLog, Level: "warn", Message: strings.Repeat("a warning of some length ", 6)})
		r.emit(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonComplete})

		out := both.String()
		if strings.Contains(out, "\x1b[1m") != color {
			t.Errorf("color %v: got %q", color, out)
		}
		text := regexp.MustCompile("\x1b\\[[0-9;]*[mK]").ReplaceAllString(out, "")
		for _, want := range []string{"3 files, 6.9 MB", "\n\n" + link + "\n\n", "catdrop get '<link>'", "30 minutes from now", "✓ done"} {
			if !strings.Contains(text, want) {
				t.Errorf("color %v: %q is missing from:\n%s", color, want, text)
			}
		}
		for _, line := range strings.Split(text, "\n") {
			if line != link && cells(line) >= 60 {
				t.Errorf("a line is %d cells wide in a window of 60: %q", cells(line), line)
			}
		}
	}
}

// TestLongListing: an offer of thousands of files must not push its own
// summary off the screen, and says how many it did not name.
func TestLongListing(t *testing.T) {
	var errb bytes.Buffer
	r := &renderer{out: &bytes.Buffer{}, screen: screen{w: &errb, tty: true, width: func() int { return 80 }}}
	files := make([]engine.FileInfo, 500)
	for i := range files {
		files[i] = engine.FileInfo{Name: fmt.Sprintf("照片/%03d.jpg", i), Size: 1000}
	}
	r.emit(engine.Event{Event: engine.EvManifest, Mode: "send", Files: files, TotalSize: 500000})
	if n := strings.Count(errb.String(), "\n"); n > listed+4 {
		t.Errorf("the listing is %d lines long", n)
	}
	if want := fmt.Sprintf("and %d more", 500-strings.Count(errb.String(), ".jpg")); !strings.Contains(errb.String(), want) {
		t.Errorf("the listing does not end with %q:\n%s", want, errb.String())
	}
	errb.Reset()
	r.listing(files, true)
	if n := strings.Count(errb.String(), ".jpg"); n != 500 {
		t.Errorf("asked for all of it, the listing names %d files of 500", n)
	}
}

func TestWrapAndCells(t *testing.T) {
	if got := wrap("one two three four five six", 20); !slices.Equal(got, []string{"one two three four", "five six"}) {
		t.Errorf("wrap = %q", got)
	}
	long := "/a/path/that/is/longer/than/the/window/and/has/to/stay/whole"
	if got := wrap("saved to "+long+" just now", 20); !slices.Contains(got, long) {
		t.Errorf("wrap broke a path: %q", got)
	}
	if got := wrap("first\n  second", 20); !slices.Equal(got, []string{"first", "  second"}) {
		t.Errorf("wrap = %q", got)
	}
	if got := wrap("saved two  spaces.txt", 40); !slices.Equal(got, []string{"saved two  spaces.txt"}) {
		t.Errorf("wrap changed a name: %q", got)
	}
	for s, want := range map[string]int{"abc": 3, "héllo": 5, "e\u0301": 1, "漢字": 4, "🐈": 2, "": 0} {
		if got := cells(s); got != want {
			t.Errorf("cells(%q) = %d, want %d", s, got, want)
		}
	}
	if got := fit("漢字漢字漢字", 7); cells(got) > 7 || !strings.Contains(got, "…") {
		t.Errorf("fit = %q, %d cells", got, cells(got))
	}
}

func TestClock(t *testing.T) {
	now := time.Date(2026, 3, 4, 22, 0, 0, 0, time.Local)
	if got := clock(now.Add(time.Hour), now); got != "23:00" {
		t.Errorf("today: %q", got)
	}
	// "It works until 09:00" said at ten in the evening is no use at all.
	if got := clock(now.Add(11*time.Hour), now); got != "09:00 on Thu 5 Mar" {
		t.Errorf("tomorrow: %q", got)
	}
}

func TestCutName(t *testing.T) {
	for _, tc := range []struct{ path, name, want string }{
		{"/in/trip/beach.jpg", "trip/beach.jpg", "/in/"},
		{"/in/trip/beach (2).jpg", "trip/beach.jpg", "/in"},
		{"beach.jpg", "beach.jpg", "."},
	} {
		if got := cutName(filepath.FromSlash(tc.path), tc.name); filepath.Clean(got) != filepath.Clean(filepath.FromSlash(tc.want)) {
			t.Errorf("cutName(%q, %q) = %q, want %q", tc.path, tc.name, got, tc.want)
		}
	}
}

// TestRenderInterruptions is what each side is told of a connection that
// drops: that it did, once, and that it is back.
func TestRenderInterruptions(t *testing.T) {
	show := func(evs ...engine.Event) string {
		var errb bytes.Buffer
		r := &renderer{out: &bytes.Buffer{}, screen: screen{w: &errb, width: func() int { return 80 }}}
		for _, ev := range evs {
			r.emit(ev)
		}
		return errb.String()
	}
	moving := engine.Event{Event: engine.EvProgress, File: "a", Done: 1, Total: 9}
	got := show(moving, engine.Event{Event: engine.EvStalled}, engine.Event{Event: engine.EvReconnecting},
		engine.Event{Event: engine.EvReconnecting}, moving, moving)
	if strings.Count(got, "dropped") != 1 || strings.Count(got, "connected again") != 1 {
		t.Errorf("a download that dropped once and came back says:\n%s", got)
	}

	peer := func(state string) engine.Event {
		return engine.Event{Event: engine.EvPeer, Peer: "ab12cd", State: state}
	}
	if got := show(peer("connected"), peer("gone")); !strings.Contains(got, "can come back") {
		t.Errorf("a recipient who left early shows as:\n%s", got)
	}
	if got := show(peer("connected"), peer("done"), peer("gone")); strings.Contains(got, "disconnected") {
		t.Errorf("a recipient who finished and left shows as:\n%s", got)
	}
}
