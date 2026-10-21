package session

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// humanBytes formats a byte count for humans reading log lines and progress.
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

// Printable makes a peer-chosen string safe to write to a terminal.
//
// File names, the hint and the text of an ERR frame are all picked by the
// sender, and printed raw they could carry escape sequences that move the
// cursor or rewrite earlier lines, or a U+202E that reverses what follows,
// so a recipient would approve a listing the sender drew. Every rune
// strconv would not print as-is, and every byte that is not UTF-8, is
// written as a Go escape instead; everything else, quotes included, is kept.
// The one exception is the zero-width joiners, which only shape the glyphs
// on either side of them and which emoji sequences and Persian names need.
func Printable(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case !strconv.IsPrint(r) && !unicode.Is(unicode.Join_Control, r):
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}
