// Package human phrases numbers the way a person reads them.
//
// The terminal, the desktop app and the browser all show the same transfer,
// often side by side: the size in the sender's description, written here, is
// read on the recipient's screen beside a size the page worked out for
// itself. So there is one way to write a size, and testdata/size-vectors.json
// holds every implementation of it to the same answers.
package human

import (
	"fmt"
	"math"
	"time"
)

var units = [...]string{"kB", "MB", "GB", "TB", "PB", "EB"}

// Bytes writes a byte count in decimal units, as the file managers of macOS
// and most Linux desktops do: "1 byte", "430 kB", "6.9 MB", "120 GB". It has
// at most one decimal, and none once there are three digits before it.
//
// It works in integers, so that no two implementations can round apart.
func Bytes(n uint64) string {
	switch {
	case n == 1:
		return "1 byte"
	case n < 1000:
		return fmt.Sprintf("%d bytes", n)
	}
	// Room for the rounding below. Nothing real is within an exabyte of the
	// largest size there is, but a peer may claim to be.
	n = min(n, math.MaxUint64-1e18)

	div, u := uint64(1000), 0
	// The unit is chosen after rounding, so that 999,950 bytes is 1 MB and
	// never 1000 kB.
	for u < len(units)-1 && (n+div/2)/div >= 1000 {
		div *= 1000
		u++
	}
	tenths := (n + div/20) / (div / 10)
	switch {
	case tenths >= 1000:
		return fmt.Sprintf("%d %s", (n+div/2)/div, units[u])
	case tenths%10 == 0:
		return fmt.Sprintf("%d %s", tenths/10, units[u])
	default:
		return fmt.Sprintf("%d.%d %s", tenths/10, tenths%10, units[u])
	}
}

// Count phrases a number of things: "1 file", "3 files".
func Count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// Duration phrases a length of time to its two largest parts, or one when
// the second is nothing: "45 seconds", "30 minutes", "1 hour 5 minutes",
// "7 days".
func Duration(d time.Duration) string {
	d = max(d, 0).Round(time.Second)
	parts := []struct {
		n    int
		what string
	}{
		{int(d / (24 * time.Hour)), "day"},
		{int(d / time.Hour % 24), "hour"},
		{int(d / time.Minute % 60), "minute"},
		{int(d / time.Second % 60), "second"},
	}
	for i, p := range parts {
		if p.n == 0 {
			continue
		}
		s := Count(p.n, p.what)
		if i+1 < len(parts) && parts[i+1].n > 0 {
			s += " " + Count(parts[i+1].n, parts[i+1].what)
		}
		return s
	}
	return "0 seconds"
}
