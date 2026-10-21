package session

import "testing"

// TestPrintable covers the strings a sender chooses and the recipient's
// terminal displays: nothing in them may act on the terminal.
func TestPrintable(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"report.pdf", "report.pdf"},
		{`say "hi" \ bye`, `say "hi" \ bye`},
		{"réport \U0001f468\u200d\U0001f469\u200d\U0001f467.png", "réport \U0001f468\u200d\U0001f469\u200d\U0001f467.png"},
		{"evil\x1b[2K\rreport.pdf", `evil\x1b[2K\rreport.pdf`},
		{"a\nb\tc", `a\nb\tc`},
		{"photo\u202egpj.exe", `photo\u202egpj.exe`},
		{"zero\u200bwidth", `zero\u200bwidth`},
		{"\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645.txt", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645.txt"},
		{"c1\u009bcsi", `c1\u009bcsi`},
		{"bad\x9butf8", `bad\x9butf8`},
		{"", ""},
	} {
		if got := Printable(tc.in); got != tc.want {
			t.Errorf("Printable(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
