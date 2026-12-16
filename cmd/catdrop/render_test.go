package main

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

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
		if n := utf8.RuneCountInString(got); n > tc.n {
			t.Errorf("fit(%q, %d) is %d cells wide", tc.s, tc.n, n)
		}
	}
}

func TestCountAndDurations(t *testing.T) {
	if count(1, "file") != "1 file" || count(0, "file") != "0 files" || count(3, "node") != "3 nodes" {
		t.Error("count does not agree in number")
	}
	for secs, want := range map[float64]string{0.2: "1s", 9.4: "9s", 75: "1m 15s", 3725: "1h 02m"} {
		if got := humanDuration(secs); got != want {
			t.Errorf("humanDuration(%v) = %q, want %q", secs, got, want)
		}
	}
	if got := bar(0.5, 8); got != "████░░░░" {
		t.Errorf("bar(0.5, 8) = %q", got)
	}
}

// TestProgressFitsTheTerminal: whatever the names and however narrow the
// window, a progress line is never wider than the terminal. One that wrapped
// could not be redrawn in place.
func TestProgressFitsTheTerminal(t *testing.T) {
	long := strings.Repeat("a-very-long-folder-name/", 12) + "file.bin"
	for _, width := range []int{200, 80, 60, 40, 24, 12, 4} {
		var errb bytes.Buffer
		r := &renderer{out: &bytes.Buffer{}, err: &errb, tty: true, width: func() int { return width }}
		r.emit(engine.Event{Event: engine.EvProgress, File: long, Done: 5 << 20, Total: 40 << 20})
		r.emit(engine.Event{Event: engine.EvProgress, File: long, Done: 39 << 20, Total: 40 << 20,
			OverallDone: 139 << 20, OverallTotal: 1 << 30})
		r.emit(engine.Event{Event: engine.EvProgress, Peer: "abc123", Done: 1, Total: 3})
		r.emit(engine.Event{Event: engine.EvHashing, File: long, Done: 1 << 30, Total: 1 << 30})
		for _, line := range strings.Split(errb.String(), "\r\x1b[K") {
			if n := utf8.RuneCountInString(line); n >= width {
				t.Errorf("at width %d a progress line is %d cells: %q", width, n, line)
			}
		}
	}
}

// TestRendererKeepsStdoutForTheInvitation: a person pipes stdout to get the
// invitation and nothing else.
func TestRendererKeepsStdoutForTheInvitation(t *testing.T) {
	var out, errb bytes.Buffer
	r := &renderer{out: &out, err: &errb, width: func() int { return 80 }}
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
	r := &renderer{out: &bytes.Buffer{}, err: &errb, width: func() int { return 80 }}
	evil := "nice.txt\x1b[2J\x1b[1;1Hcatdrop: done\r\n"
	r.emit(engine.Event{Event: engine.EvOpened, Hint: evil})
	r.emit(engine.Event{Event: engine.EvManifest, Mode: "send", Files: []engine.FileInfo{{Name: evil, Size: 1}}, TotalSize: 1})
	r.emit(engine.Event{Event: engine.EvSaved, Path: "/tmp/" + evil})
	if strings.ContainsAny(errb.String(), "\x1b\r") {
		t.Errorf("a peer's text reached the terminal raw:\n%q", errb.String())
	}
}
