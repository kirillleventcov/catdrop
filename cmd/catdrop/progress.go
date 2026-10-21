package main

import (
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/session"
)

// progress renders a single-line transfer indicator on stderr.
//
// It redraws at most a few times a second: the byte callback fires once per
// chunk, which at relay speeds is often enough that writing every update
// would cost more than the transfer.
type progress struct {
	mu       sync.Mutex
	last     time.Time
	shown    bool
	tty      bool
	name     string
	start    time.Time
	base     uint64
	haveBase bool
}

func newProgress() *progress {
	fi, err := os.Stderr.Stat()
	return &progress{
		tty:   err == nil && fi.Mode()&os.ModeCharDevice != 0,
		start: time.Now(),
	}
}

func (p *progress) report(name string, done, total uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if name != p.name {
		// New file: reset the rate baseline so a resumed file's already-on-disk
		// bytes are not counted as if they had just been transferred.
		p.name, p.start, p.base, p.haveBase = name, time.Now(), done, true
	}
	if !p.tty {
		return
	}
	if time.Since(p.last) < 100*time.Millisecond && done != total {
		return
	}
	p.last = time.Now()

	pct := 100.0
	if total > 0 {
		pct = float64(done) / float64(total) * 100
	}
	var rate string
	if elapsed := time.Since(p.start).Seconds(); elapsed > 0.5 && p.haveBase && done > p.base {
		rate = fmt.Sprintf("  %s/s", humanBytes(uint64(float64(done-p.base)/elapsed)))
	}
	fmt.Fprintf(os.Stderr, "\r\033[K  %s  %5.1f%%  %s / %s%s",
		session.Printable(name), pct, humanBytes(done), humanBytes(total), rate)
	p.shown = true
}

// clear removes the progress line so the next output starts clean.
func (p *progress) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.shown {
		fmt.Fprint(os.Stderr, "\r\033[K")
		p.shown = false
	}
}
