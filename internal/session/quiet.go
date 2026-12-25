package session

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	// quietLimit is how long nothing at all may cross while the client is
	// owed something. A computer that went to sleep or lost its power closes
	// no connection, so silence is the only sign of it there is. It is
	// silence that counts and not how long a chunk takes, which over a poor
	// line can be longer than this.
	quietLimit = 45 * time.Second

	// storeLimit is that for an uploaded file's receipt. Up to several
	// megabytes of the file are still on their way when the last of it has
	// been written, and then it waits for a disk.
	storeLimit = 5 * time.Minute

	// stallNotice is how long nothing may cross before OnStall hears of it.
	stallNotice = 5 * time.Second

	// piece is how much is written at a time, so that a write that is slow
	// is not taken for one that is stuck, and shows as progress.
	piece = 64 << 10
)

// quietConn is the client's stream. It gives up on a read or a write once
// nothing has moved for as long as limit, remembers how the stream broke, and
// tells how many bytes have gone each way.
type quietConn struct {
	net.Conn

	limit   time.Duration // for one read or one piece of a write
	notice  time.Duration // how long nothing may move before onStall
	onStall func()        // may be nil; called from another goroutine
	moved   func(n int)   // may be nil; hears of bytes read or written

	mu    sync.Mutex
	cut   bool  // cancelled: the deadline that ended it has to stay
	broke error // what the stream failed with
}

// cancel ends whatever read or write is under way, and any after it.
func (q *quietConn) cancel() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.cut = true
	q.Conn.SetDeadline(expired)
}

func (q *quietConn) arm(set func(time.Time) error, limit time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.cut {
		set(time.Now().Add(limit))
	}
}

// settle notes how a read or write went.
func (q *quietConn) settle(n int, err error) {
	if err != nil {
		q.mu.Lock()
		if q.broke == nil && !q.cut {
			q.broke = err
		}
		q.mu.Unlock()
	}
	if n > 0 && q.moved != nil {
		q.moved(n)
	}
}

// watch starts the clock on a stall, and returns what stops it.
func (q *quietConn) watch() func() bool {
	if q.onStall == nil {
		return func() bool { return true }
	}
	return time.AfterFunc(q.notice, q.onStall).Stop
}

func (q *quietConn) Read(p []byte) (int, error) {
	q.arm(q.Conn.SetReadDeadline, q.limit)
	stop := q.watch()
	n, err := q.Conn.Read(p)
	stop()
	q.settle(n, err)
	return n, err
}

func (q *quietConn) Write(p []byte) (int, error) {
	var sent int
	for {
		part := p[sent:min(sent+piece, len(p))]
		q.arm(q.Conn.SetWriteDeadline, q.limit)
		stop := q.watch()
		n, err := q.Conn.Write(part)
		stop()
		sent += n
		q.settle(n, err)
		if err != nil || sent == len(p) {
			return sent, err
		}
	}
}

// lost reports whether the stream broke of itself, and whether the other side
// closed it, which it does on purpose: a connection that is only cut off goes
// quiet instead.
func (q *quietConn) lost() (lost, closed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.broke != nil, HungUp(q.broke)
}

// HungUp reports whether err says that the other side closed the connection.
// A computer that vanishes says nothing, so this one is there, and has
// stopped or is about to.
func HungUp(err error) bool {
	// The tunnel's network stack has no ECONNRESET, only its text.
	return err != nil && (errors.Is(err, io.EOF) || strings.Contains(err.Error(), "reset by peer"))
}

// mend forgets that the stream broke, once the reason turns out to be one the
// other side gave in words.
func (q *quietConn) mend() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.broke = nil
}
