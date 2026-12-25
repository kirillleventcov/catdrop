package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"golang.org/x/term"
	"golang.org/x/text/width"
)

// screen is somewhere text for a person goes.
//
// On a terminal each message is a line with a mark before it, wrapped between
// words, in colour. Anywhere else (a file, a pipe, a service's log) it is one
// plain line that says which program it is from, whatever its length.
type screen struct {
	w     io.Writer
	tty   bool // lines can be redrawn, and wrap at an edge
	color bool
	// width returns how many columns there are.
	width func() int
}

// newScreen describes f. Colour is left out where the person has said they
// do not want any (https://no-color.org).
func newScreen(f *os.File) screen {
	s := screen{w: f, width: func() int { return 80 }}
	fd := int(f.Fd())
	if !term.IsTerminal(fd) || os.Getenv("TERM") == "dumb" || !enableEscapes(f) {
		return s
	}
	s.tty = true
	s.color = os.Getenv("NO_COLOR") == ""
	s.width = func() int {
		if w, _, err := term.GetSize(fd); err == nil && w > 0 {
			return w
		}
		return 80
	}
	return s
}

// stderr is where everything said to a person goes; stdout is kept for what
// a program might want.
var stderr = newScreen(os.Stderr)

// The styles, by the terminal's own colours, so that they suit its theme.
const (
	bold   = "1"
	dim    = "2"
	red    = "31"
	green  = "32"
	yellow = "33"
)

// paint sets s in a style, if there is colour to set it in.
func (s screen) paint(style, text string) string {
	if !s.color || text == "" {
		return text
	}
	return "\x1b[" + style + "m" + text + "\x1b[0m"
}

// A mark says what kind of message a line is, at a glance.
type mark struct{ sign, style, word string }

var (
	markNote = mark{sign: "·", style: dim}
	markDone = mark{sign: "✓", style: green}
	markWarn = mark{sign: "!", style: bold + ";" + yellow, word: "WARNING: "}
	markFail = mark{sign: "✗", style: red}
	markNone = mark{sign: " "}
)

// say writes one message.
func (s screen) say(m mark, format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	if !s.tty {
		const name = "catdrop: "
		fmt.Fprintln(s.w, name+m.word+strings.ReplaceAll(text, "\n", "\n"+strings.Repeat(" ", len(name))))
		return
	}
	for i, line := range wrap(text, s.width()-3) {
		lead := "  "
		if i == 0 {
			lead = s.paint(m.style, m.sign) + " "
		}
		fmt.Fprintln(s.w, lead+line)
	}
}

func note(format string, args ...any) { stderr.say(markNote, format, args...) }
func done(format string, args ...any) { stderr.say(markDone, format, args...) }
func warn(format string, args ...any) { stderr.say(markWarn, format, args...) }

// wrap breaks text into lines of at most n cells, between words. A word that
// is longer than that, which a path or an address can be, is left whole: cut
// in two it could not be copied. Line breaks already in the text are kept,
// and with them any indent that follows.
func wrap(text string, n int) []string {
	n = max(n, 20)
	var out []string
	for _, para := range strings.Split(text, "\n") {
		body := strings.TrimLeft(para, " ")
		indent := para[:len(para)-len(body)]
		line := indent
		// Split at each space rather than each run of them: in a file name
		// two in a row are part of the name.
		for i, word := range strings.Split(body, " ") {
			switch {
			case i == 0:
				line += word
			case word != "" && cells(line)+1+cells(word) > n:
				out = append(out, strings.TrimRight(line, " "))
				line = indent + word
			default:
				line += " " + word
			}
		}
		out = append(out, line)
	}
	return out
}

// cells is how many columns s takes up on a terminal. Chinese, Japanese and
// Korean characters and most emoji take two, and combining marks none.
func cells(s string) int {
	n := 0
	for _, r := range s {
		n += runeCells(r)
	}
	return n
}

func runeCells(r rune) int {
	if r < 0x300 {
		return 1
	}
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

// fit shortens s to at most n cells by cutting out its middle, which for a
// path keeps both the folder it starts in and the file's own name in view.
func fit(s string, n int) string {
	if cells(s) <= n {
		return s
	}
	rs := []rune(s)
	if n <= 1 {
		if n == 1 && runeCells(rs[0]) == 1 {
			return string(rs[:1])
		}
		return ""
	}
	take := func(room int, next func() rune) (got []rune) {
		for {
			r := next()
			if room -= runeCells(r); room < 0 {
				return got
			}
			got = append(got, r)
		}
	}
	i, j := 0, len(rs)
	head := take((n-1)/2, func() rune { i++; return rs[i-1] })
	tail := take(n-1-(n-1)/2, func() rune { j--; return rs[j] })
	for a, b := 0, len(tail)-1; a < b; a, b = a+1, b-1 {
		tail[a], tail[b] = tail[b], tail[a]
	}
	return string(head) + "…" + string(tail)
}

// pad fills s out to n cells.
func pad(s string, n int) string { return s + strings.Repeat(" ", max(0, n-cells(s))) }

// tidyPath writes a path the way a person would: whole, and with ~ for their
// own folder. "." says nothing about where files are about to go.
func tidyPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == string(filepath.Separator) {
		return abs
	}
	if abs == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(abs, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rest
	}
	return abs
}
