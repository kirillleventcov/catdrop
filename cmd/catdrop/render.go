package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/human"
	"github.com/kirillleventcov/catdrop/internal/qr"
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
	screen
	// outTTY says stdout is the terminal too, so the invitation is being
	// read off it, and is set apart from what is around it.
	outTTY bool
	// qr asks for the invitation as a QR code besides.
	qr bool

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

	finished []string // the people who are done, by label

	dropped bool // the connection dropped, and nothing has moved since

	// What the transfer came to, for the line that sums it up.
	sharing  bool   // this side gave out an invitation
	offered  int    // files in the offer
	offerLen uint64 // bytes in the offer
	files    int    // files saved, received or uploaded so far
	bytes    uint64 // bytes received into a drop box
	savedTo  string // the folder a download went into
	slow     *time.Timer
}

func newRenderer(jsonMode bool) *renderer {
	return &renderer{
		json:   jsonMode,
		out:    os.Stdout,
		screen: stderr,
		outTTY: term.IsTerminal(int(os.Stdout.Fd())),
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

// say writes one message, clearing any progress line first.
func (r *renderer) say(m mark, format string, args ...any) {
	r.clearLocked()
	r.screen.say(m, format, args...)
}

// plain writes one line with nothing before it, for listings.
func (r *renderer) plain(format string, args ...any) {
	r.clearLocked()
	fmt.Fprintf(r.w, format+"\n", args...)
}

func (r *renderer) clearLocked() {
	if r.shown {
		fmt.Fprint(r.w, "\r\033[K")
		r.shown = false
	}
}

// clear removes the progress line, so that a prompt can be written.
func (r *renderer) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearLocked()
}

// transient writes a line that the next one replaces: something true only
// for the moment.
func (r *renderer) transient(text string) {
	r.clearLocked()
	fmt.Fprint(r.w, "  "+r.paint(dim, fit(text, max(0, r.width()-3))))
	r.shown = true
}

func (r *renderer) human(ev engine.Event) {
	// Everything a peer chose is made safe for a terminal before it is
	// written: file names, the hint, and the peer's error text.
	p := session.Printable

	if r.slow != nil && ev.Event != engine.EvLog {
		r.slow.Stop()
		r.slow = nil
	}

	switch ev.Event {
	case engine.EvLog:
		if ev.Level == "warn" {
			r.say(markWarn, "%s", ev.Message)
		} else {
			r.say(markNote, "%s", ev.Message)
		}

	case engine.EvHashing:
		r.progress("preparing:"+ev.File, "preparing "+p(ev.File), ev.Done, ev.Total)

	case engine.EvOffer:
		r.say(markNote, "offering %s, %s", human.Count(len(ev.Files), "file"), human.Bytes(ev.TotalSize))

	case engine.EvNetwork:
		// The engine explains the route in log events; nothing to add.

	case engine.EvInvitation:
		r.invitation(ev)

	case engine.EvPeer:
		who := r.paint(bold, ev.Peer)
		switch {
		case ev.State == "connected" && r.inbox:
			r.say(markNote, "%s connected", who)
		case ev.State == "connected":
			r.say(markNote, "recipient %s connected", who)
		case ev.State == "done" && r.inbox:
			r.finished = append(r.finished, ev.Peer)
			r.say(markDone, "%s has finished uploading", who)
		case ev.State == "done":
			r.finished = append(r.finished, ev.Peer)
			r.say(markDone, "recipient %s has everything", who)
		case ev.State == "gone" && !slices.Contains(r.finished, ev.Peer) && r.inbox:
			r.say(markNote, "%s has disconnected, and can come back while this is running", who)
		case ev.State == "gone" && !slices.Contains(r.finished, ev.Peer):
			r.say(markNote, "recipient %s has disconnected before having everything, and can come back while this is running", who)
		}

	case engine.EvStalled:
		if r.tty {
			r.transient("nothing has come through for a few seconds; waiting…")
		}

	case engine.EvReconnecting:
		if !r.dropped { // each further try says it again
			r.say(markWarn, "the connection dropped; reaching the other side again")
		}
		r.dropped = true
		if r.tty {
			r.transient("reconnecting…")
		}

	case engine.EvProgress:
		if r.dropped {
			r.dropped = false
			r.series = "" // the pause says nothing about the speed
			r.say(markNote, "connected again")
		}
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
		r.files++
		r.bytes += ev.Total
		if r.tty {
			r.say(markDone, "%s  %s", p(tidyPath(ev.Path)), r.paint(dim, human.Bytes(ev.Total)))
		} else {
			r.say(markDone, "received %s (%s)", p(ev.Path), human.Bytes(ev.Total))
		}

	case engine.EvOpened:
		if ev.Hint != "" {
			r.say(markNote, "the sender describes this as: %s", p(ev.Hint))
		}

	case engine.EvConnecting:
		if !r.tty {
			r.say(markNote, "connecting...")
			return
		}
		r.transient("connecting…")
		// A sender that has stopped never answers, and it takes a while
		// to be sure of that. Say so before it looks like a hang.
		r.slow = time.AfterFunc(5*time.Second, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.slow != nil {
				r.transient("still connecting… no answer yet; the other side may have stopped")
			}
		})

	case engine.EvManifest:
		if ev.Mode != "send" {
			return
		}
		r.offered, r.offerLen = len(ev.Files), ev.TotalSize
		r.listing(ev.Files, false)

	case engine.EvSaved:
		r.files++
		r.savedTo = cutName(ev.Path, ev.File)
		switch {
		case !r.tty:
			r.plain("  saved %s", p(ev.Path))
		case r.offered <= listed: // more than that, the last line counts them
			// Within the folder the last line names.
			name, err := filepath.Rel(r.savedTo, ev.Path)
			if err != nil {
				name = ev.Path
			}
			r.say(markDone, "%s", p(name))
		}

	case engine.EvUploaded:
		r.files++
		if r.tty {
			r.say(markDone, "%s", p(ev.File))
		} else {
			r.plain("  uploaded %s", p(ev.File))
		}

	case engine.EvEnd:
		r.clearLocked()
		switch ev.Reason {
		case engine.ReasonComplete:
			r.say(markDone, "done%s", r.summary())
		case engine.ReasonExpired:
			if ev.Message != "" {
				r.say(markFail, "%s; it has stopped working", ev.Message)
			} else {
				r.say(markNote, "expired; the invitation has stopped working")
			}
		case engine.ReasonInterrupted:
			if ev.Message != "" {
				r.say(markNote, "%s", ev.Message)
			} else {
				r.say(markNote, "stopped; the invitation has stopped working")
			}
		}
		// ReasonError is printed by main, from the error returned.
	}
}

// summary says what a finished transfer came to.
func (r *renderer) summary() string {
	switch {
	case r.sharing && r.files > 0:
		return fmt.Sprintf(": received %s, %s. The invitation has stopped working", human.Count(r.files, "file"), human.Bytes(r.bytes))
	case r.sharing:
		return "; the invitation has stopped working"
	case r.files > 0 && r.offered > 0 && r.savedTo != "":
		return fmt.Sprintf(": %s, %s, in %s", human.Count(r.files, "file"), human.Bytes(r.offerLen), session.Printable(tidyPath(r.savedTo)))
	case r.files > 0:
		return fmt.Sprintf(": %s uploaded", human.Count(r.files, "file"))
	}
	return ""
}

// cutName takes the name a file was offered under off the end of the path it
// was saved at, which leaves the folder the whole download went into. A file
// saved under another name, because its own was taken, leaves its folder.
func cutName(path, name string) string {
	if dir, ok := strings.CutSuffix(path, filepath.FromSlash(name)); ok {
		if dir == "" {
			return "."
		}
		return dir
	}
	dir := filepath.Dir(path)
	for range strings.Count(name, "/") {
		dir = filepath.Dir(dir)
	}
	return dir
}

// invitation hands over the invitation, and says what to do with it.
func (r *renderer) invitation(ev engine.Event) {
	r.clearLocked()
	r.sharing = true
	r.inbox = ev.Mode == "receive"
	apart := r.tty && r.outTTY
	if apart {
		fmt.Fprintln(r.w)
		fmt.Fprintln(r.out, r.paint(bold, ev.Invitation))
		fmt.Fprintln(r.w)
	} else {
		fmt.Fprintln(r.out, ev.Invitation)
	}

	link := strings.Contains(ev.Invitation, "://")
	who := "exactly one person"
	switch {
	case ev.Anyone:
		who = "whoever you like: anyone who has it can use it"
	case ev.Recipients > 1:
		who = fmt.Sprintf("up to %d people", ev.Recipients)
	}
	what, verb, files := "invitation", "get", ""
	if link {
		what = "link"
	}
	if r.inbox {
		verb, files = "put", " <files>"
	}
	command := fmt.Sprintf("catdrop %s '<%s>'%s", verb, what, files)
	until := time.Unix(ev.ExpiresAt, 0)

	if r.qr {
		r.code(ev.Invitation, link)
	}
	if !r.tty {
		how := "They run: " + command
		if link {
			how += ", or open it in a browser"
		}
		r.say(markNote, "give that to %s. %s", who, how)
		if ev.ExpiresAt != 0 {
			r.say(markNote, "it works until %s, or until this command stops", clock(until, time.Now()))
		}
		return
	}
	how := "They run"
	if link {
		how = "They open it in a browser, or run"
	}
	r.say(markNone, "Give that to %s. %s", who, how)
	r.plain("    %s", r.paint(bold, command))
	if ev.ExpiresAt != 0 {
		r.say(markNone, "It works until %s (%s from now), or until you press Ctrl-C.",
			clock(until, time.Now()), human.Duration(time.Until(until).Round(time.Minute)))
	}
	r.plain("")
}

// code draws the invitation as a QR code, or says why there is none.
func (r *renderer) code(invitation string, link bool) {
	if !r.tty {
		r.say(markWarn, "a QR code needs a terminal to be drawn on")
		return
	}
	if !link {
		r.say(markWarn, "no QR code: a phone opens a link, and with no node or broker to serve one this invitation is not a link")
		return
	}
	c, err := qr.Encode(invitation, qr.Low)
	switch {
	case err != nil:
		r.say(markWarn, "no QR code: the invitation is %v", err)
	case c.Width() > r.width():
		r.say(markWarn, "no QR code: it needs a window at least %d columns wide, and this one has %d", c.Width(), r.width())
	default:
		fmt.Fprintln(r.w, c.Terminal())
	}
}

// clock writes a time of day, and the day as well unless it is today.
func clock(t, now time.Time) string {
	y1, d1 := t.Year(), t.YearDay()
	if y2, d2 := now.Year(), now.YearDay(); y1 == y2 && d1 == d2 {
		return t.Format("15:04")
	}
	return t.Format("15:04 on Mon 2 Jan")
}

// listed is how many files of an offer are listed on a terminal before the
// rest are counted instead. An offer of thousands would otherwise scroll its
// own summary, and the question about it, out of sight.
const listed = 24

// listing shows what is on offer. whole lists every file, however many.
func (r *renderer) listing(files []engine.FileInfo, whole bool) {
	p := session.Printable
	if !r.tty {
		r.plain("\nOffered: %s, %s in all", human.Count(len(files), "file"), human.Bytes(r.offerLen))
		for _, f := range files {
			r.plain("  %s  (%s)", p(f.Name), human.Bytes(f.Size))
		}
		r.plain("")
		return
	}
	shown := files
	if !whole && len(files) > listed {
		shown = files[:listed-4]
	}
	// One column for the names, as wide as the widest or as fits.
	const sizeCells = 9
	wide := 0
	for _, f := range shown {
		wide = max(wide, cells(p(f.Name)))
	}
	wide = max(8, min(wide, r.width()-1-2-2-sizeCells))
	r.plain("")
	for _, f := range shown {
		r.plain("  %s  %s", pad(fit(p(f.Name), wide), wide), r.paint(dim, fmt.Sprintf("%*s", sizeCells, human.Bytes(f.Size))))
	}
	if rest := len(files) - len(shown); rest > 0 {
		r.plain("  %s", r.paint(dim, fmt.Sprintf("and %d more", rest)))
	}
	r.plain("")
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
	tail := fmt.Sprintf("%3.0f%%  %s of %s", frac*100, human.Bytes(done), human.Bytes(total))
	if elapsed := now.Sub(r.start).Seconds(); elapsed > 1 && done > r.base && done < total {
		rate := float64(done-r.base) / elapsed
		tail += fmt.Sprintf("  %s/s  %s left", human.Bytes(uint64(rate)), humanDuration(float64(total-done)/rate))
	}

	// Two spaces lead the line, two separate each part, and the last column
	// stays empty: a terminal wraps when it is written to.
	width := r.width() - 1
	const barWidth = 16
	room := width - 2 - 2 - len(tail)
	line := "  "
	switch {
	case room >= barWidth+2+6:
		full, empty := bar(frac, barWidth)
		line += fit(subject, room-barWidth-2) + "  " + r.paint(green, full) + r.paint(dim, empty) + "  " + tail
	case room >= 8:
		line += fit(subject, room) + "  " + tail
	default:
		line += fit(tail, max(0, width-2))
	}
	fmt.Fprint(r.w, "\r\033[K"+line)
	r.shown = true
}

// bar draws a progress bar n cells wide, in two parts: what is done and what
// is left.
func bar(frac float64, n int) (full, empty string) {
	k := int(frac*float64(n) + 0.5)
	return strings.Repeat("█", k), strings.Repeat("░", n-k)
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
