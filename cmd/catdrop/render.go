package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/session"

	"golang.org/x/term"
)

// renderer shows a transfer's events to whoever is watching.
//
// For a person it writes sentences and a one-line progress indicator to
// stderr, and keeps stdout for the one thing worth piping: the invitation.
// With --json it writes every event to stdout as one JSON object per line and
// nothing else, which is what the desktop app reads.
type renderer struct {
	json bool
	out  io.Writer // stdout
	err  io.Writer // stderr
	tty  bool      // stderr is a terminal, so a progress line can be redrawn

	mu    sync.Mutex
	shown bool // a progress line is on screen
	inbox bool // this is a drop box, so the people who come are uploading
	// The rate is measured over one series of progress reports: a whole
	// download, or what one recipient has been sent. It starts again when
	// the series changes, and from where that series stood, so that what a
	// resumed transfer already had on disk is not counted as just arrived.
	series string
	start  time.Time
	base   uint64
	// width returns how many columns the terminal has.
	width func() int
}

func newRenderer(jsonMode bool) *renderer {
	return &renderer{
		json: jsonMode,
		out:  os.Stdout,
		err:  os.Stderr,
		tty:  term.IsTerminal(int(os.Stderr.Fd())),
		width: func() int {
			if w, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && w > 0 {
				return w
			}
			return 80
		},
	}
}

// emit is the engine.Emit this renderer offers.
func (r *renderer) emit(ev engine.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.json {
		b, err := json.Marshal(ev)
		if err == nil {
			r.out.Write(append(b, '\n'))
		}
		return
	}
	r.human(ev)
}

// say writes one line to stderr, clearing any progress line first.
func (r *renderer) say(format string, args ...any) {
	r.clearLocked()
	fmt.Fprintf(r.err, "catdrop: "+format+"\n", args...)
}

// plain writes one line to stderr with no prefix, for listings.
func (r *renderer) plain(format string, args ...any) {
	r.clearLocked()
	fmt.Fprintf(r.err, format+"\n", args...)
}

func (r *renderer) clearLocked() {
	if r.shown {
		fmt.Fprint(r.err, "\r\033[K")
		r.shown = false
	}
}

// clear removes the progress line, so that a prompt can be written.
func (r *renderer) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked()
}

func (r *renderer) human(ev engine.Event) {
	// Everything a peer chose is made safe for a terminal before it is
	// written: file names, the hint, and the peer's error text.
	p := session.Printable

	switch ev.Event {
	case engine.EvLog:
		if ev.Level == "warn" {
			r.say("WARNING: %s", ev.Message)
		} else {
			r.say("%s", ev.Message)
		}

	case engine.EvHashing:
		r.progress("preparing:"+ev.File, "preparing "+p(ev.File), ev.Done, ev.Total)

	case engine.EvOffer:
		r.say("offering %s, %s in all", count(len(ev.Files), "file"), humanBytes(ev.TotalSize))

	case engine.EvNetwork:
		// The engine explains the route in log events; nothing to add.

	case engine.EvInvitation:
		r.clearLocked()
		fmt.Fprintln(r.out, ev.Invitation)
		r.inbox = ev.Mode == "receive"
		who := "exactly one person"
		switch {
		case ev.Anyone:
			who = "whoever you like: anyone who has it can use it"
		case ev.Recipients > 1:
			who = fmt.Sprintf("up to %d people", ev.Recipients)
		}
		what, verb := "invitation", "get"
		if strings.Contains(ev.Invitation, "://") {
			what = "link"
		}
		if r.inbox {
			verb = "put"
		}
		how := fmt.Sprintf("They run: catdrop %s '<%s>'", verb, what)
		if r.inbox {
			how += " <files>"
		}
		if what == "link" {
			how += ", or open it in a browser"
		}
		r.say("give that to %s. %s", who, how)
		if ev.ExpiresAt != 0 {
			r.say("it works until %s, or until this command stops",
				time.Unix(ev.ExpiresAt, 0).Format("15:04"))
		}

	case engine.EvPeer:
		switch {
		case ev.State == "connected" && r.inbox:
			r.say("%s connected", ev.Peer)
		case ev.State == "connected":
			r.say("recipient %s connected", ev.Peer)
		case ev.State == "done" && r.inbox:
			r.say("%s has finished uploading", ev.Peer)
		case ev.State == "done":
			r.say("recipient %s has everything", ev.Peer)
		}

	case engine.EvProgress:
		switch {
		case ev.Peer != "" && ev.File != "":
			// A drop box, taking one file from one person.
			r.progress("from:"+ev.Peer+":"+ev.File, p(ev.File)+" from "+ev.Peer, ev.Done, ev.Total)
		case ev.Peer != "":
			r.progress("to:"+ev.Peer, "to "+ev.Peer, ev.Done, ev.Total)
		case ev.OverallTotal > ev.Total:
			// One of several files: the name says where it has got to,
			// the numbers how much of everything is done.
			r.progress("all", p(ev.File), ev.OverallDone, ev.OverallTotal)
		default:
			r.progress("all", p(ev.File), ev.Done, ev.Total)
		}

	case engine.EvReceived:
		r.say("received %s (%s)", p(ev.Path), humanBytes(ev.Total))

	case engine.EvOpened:
		if ev.Hint != "" {
			r.say("the sender describes this as: %s", p(ev.Hint))
		}

	case engine.EvConnecting:
		r.say("connecting...")

	case engine.EvManifest:
		if ev.Mode != "send" {
			return
		}
		r.plain("\nOffered: %s, %s in all", count(len(ev.Files), "file"), humanBytes(ev.TotalSize))
		for _, f := range ev.Files {
			r.plain("  %s  (%s)", p(f.Name), humanBytes(f.Size))
		}
		r.plain("")

	case engine.EvSaved:
		r.plain("  saved %s", p(ev.Path))

	case engine.EvUploaded:
		r.plain("  uploaded %s", p(ev.File))

	case engine.EvEnd:
		r.clearLocked()
		switch ev.Reason {
		case engine.ReasonComplete:
			r.say("done")
		case engine.ReasonExpired:
			if ev.Message != "" {
				r.say("%s; it has stopped working", ev.Message)
			} else {
				r.say("expired; the invitation has stopped working")
			}
		case engine.ReasonInterrupted:
			if ev.Message != "" {
				r.say("%s", ev.Message)
			} else {
				r.say("stopped; the invitation has stopped working")
			}
		}
		// ReasonError is printed by main, from the error returned.
	}
}

// progress redraws the one-line indicator: what is moving, a bar, how much,
// how fast and how long is left. series names what is being measured.
//
// The line never exceeds the terminal's width. A line that wrapped could not
// be redrawn in place, and would scroll the screen once per report.
func (r *renderer) progress(series, subject string, done, total uint64) {
	now := time.Now()
	if series != r.series {
		r.series, r.start, r.base = series, now, done
	}
	if !r.tty {
		return
	}
	frac := 1.0
	if total > 0 {
		frac = min(1, float64(done)/float64(total))
	}
	tail := fmt.Sprintf("%3.0f%%  %s of %s", frac*100, humanBytes(done), humanBytes(total))
	if elapsed := now.Sub(r.start).Seconds(); elapsed > 1 && done > r.base && done < total {
		rate := float64(done-r.base) / elapsed
		tail += fmt.Sprintf("  %s/s  %s left", humanBytes(uint64(rate)), humanDuration(float64(total-done)/rate))
	}

	// Two spaces lead the line, two separate each part, and the last column
	// stays empty: a terminal wraps when it is written to.
	width := r.width() - 1
	const barWidth = 16
	room := width - 2 - 2 - len(tail)
	line := "  "
	switch {
	case room >= barWidth+2+6:
		line += fit(subject, room-barWidth-2) + "  " + bar(frac, barWidth) + "  " + tail
	case room >= 8:
		line += fit(subject, room) + "  " + tail
	default:
		line += fit(tail, max(0, width-2))
	}
	fmt.Fprint(r.err, "\r\033[K"+line)
	r.shown = true
}

// bar draws a progress bar n cells wide.
func bar(frac float64, n int) string {
	full := int(frac*float64(n) + 0.5)
	return strings.Repeat("█", full) + strings.Repeat("░", n-full)
}

// fit shortens s to at most n cells by cutting out its middle, which for a
// path keeps both the folder it starts in and the file's own name in view.
func fit(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	if n <= 1 {
		return string(rs[:max(0, n)])
	}
	head := (n - 1) / 2
	return string(rs[:head]) + "…" + string(rs[len(rs)-(n-1-head):])
}

// humanDuration phrases how long is left, roughly: nobody needs the seconds
// of an hour-long wait.
func humanDuration(seconds float64) string {
	switch d := time.Duration(seconds * float64(time.Second)); {
	case d < time.Second:
		return "1s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()+0.5))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// count phrases a number of things: "1 file", "3 files".
func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
