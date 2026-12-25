//go:build !js

package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// redialPauses is how long to wait before each new try at a connection that
// dropped, when the one before got nowhere. As many tries that get nowhere in
// a row are the end of it.
var redialPauses = []time.Duration{500 * time.Millisecond, 3 * time.Second, 8 * time.Second}

const (
	// redialTimeout is how long one try may take.
	redialTimeout = 30 * time.Second
	// closedTimeout is that when it was the other side that closed the
	// connection. It has most likely stopped, and gets one try in case it
	// has not.
	closedTimeout = 10 * time.Second
)

// carrier moves files over a connection, and over the next one when that
// drops. What has been moved is kept by the caller and on disk, so a new
// connection only has to go on.
//
// It gets back to one run of the other side only. The invitation dies with
// the process that made it, so once that has ended nobody answers.
type carrier struct {
	d     *door
	s     *opened // nil between connections
	em    *emitter
	total uint64 // bytes of the whole transfer

	before uint64 // bytes of the files that are through
	done   uint64 // those, and what there is of the file under way
	most   uint64 // the largest done has been
}

func (c *carrier) close() {
	if c.s != nil {
		c.s.close()
		c.s = nil
	}
}

// through counts a finished file.
func (c *carrier) through(size uint64) {
	c.before += size
	c.done = c.before
	c.most = max(c.most, c.done)
}

// watch reports a session's progress as progress through the whole transfer.
func (c *carrier) watch(s *opened) {
	throttle := newThrottle(progressInterval)
	s.sc.SetProgress(func(file string, done, total uint64) {
		c.done = c.before + done
		c.most = max(c.most, c.done)
		if throttle.allow(file, done == total) {
			c.em.emit(Event{Event: EvProgress, File: file, Done: done, Total: total,
				OverallDone: c.done, OverallTotal: c.total})
		}
	})
	s.sc.SetStall(func() { c.em.emit(Event{Event: EvStalled}) })
}

// carry runs work until it is through. When the connection breaks under it,
// it makes another and runs work again, for as long as that gets anywhere.
func (c *carrier) carry(ctx context.Context, work func(*opened) error) error {
	was := c.s.manifest
	tries := 0 // since anything last moved
	for {
		most := c.most
		c.watch(c.s)
		err := work(c.s)
		if err == nil || ctx.Err() != nil {
			return err
		}
		lost, closed := c.s.sc.Lost()
		if !lost {
			return err
		}
		c.close()
		if c.most > most {
			tries = 0
		}
		for c.s == nil {
			if tries == len(redialPauses) {
				return withCode(CodeLost, fmt.Errorf("the connection was lost and could not be made again: "+
					"the other side may have stopped, or be asleep or offline (%w)", err))
			}
			c.em.emit(Event{Event: EvReconnecting})
			select {
			case <-time.After(redialPauses[tries]):
			case <-ctx.Done():
				return ctx.Err()
			}
			tries++
			timeout := redialTimeout
			if closed {
				timeout = closedTimeout
			}
			s, derr := c.d.connect(ctx, timeout, c.em)
			switch {
			case ctx.Err() != nil:
				if s != nil {
					s.close()
				}
				return ctx.Err()
			case derr != nil && (closed || session.HungUp(derr)):
				return withCode(CodeLost, errors.New("the other side closed the connection and does not answer any more, "+
					"so it has most likely stopped"))
			case derr != nil:
				err = derr
			case !sameOffer(was, s.manifest):
				s.close()
				return errors.New("the other side is offering something else by now, so this transfer cannot go on")
			default:
				c.s = s
			}
		}
	}
}

// sameOffer reports whether two manifests are of the same transfer.
func sameOffer(a, b *wire.Manifest) bool {
	return a.Mode == b.Mode && a.TotalSize == b.TotalSize &&
		(len(a.Files) == 0 && len(b.Files) == 0 || reflect.DeepEqual(a.Files, b.Files))
}
