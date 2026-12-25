//go:build !js

// Package engine is what catdrop does, with no opinion about how it is shown:
// offering files, running a drop box, and opening an invitation to download
// or upload.
//
// Everything a person would want to watch is reported as an Event. The
// command line prints events as text, and with --json it writes them one per
// line for a program to read; the desktop app is such a program. So there is
// one implementation of a transfer and every front end shows the same thing.
//
// A process runs one transfer. Relay-only mode and the proxy route underneath
// it are process-wide and cannot be undone (see internal/transport), and an
// invitation is revoked by its process exiting, so a front end that wants
// several transfers at once starts a process for each.
package engine

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/transport"
)

// Event names. They are the "event" field of the --json output, so changing
// one breaks whatever reads it.
const (
	// EvLog is a message for the person watching. Level is "info" or "warn".
	EvLog = "log"
	// EvHashing reports progress through one file while an offer is prepared.
	EvHashing = "hashing"
	// EvOffer lists what a sender is offering: Files, TotalSize.
	EvOffer = "offer"
	// EvNetwork says how this side reaches its peer: Relay, Node, Private,
	// Hops, Via, Broker.
	EvNetwork = "network"
	// EvInvitation carries the invitation a sender hands out: Invitation,
	// Kind ("link" or "direct"), Mode, ExpiresAt, and Recipients or Anyone.
	EvInvitation = "invitation"
	// EvPeer reports a recipient's State on the sending side: "connected",
	// "done" or "gone".
	EvPeer = "peer"
	// EvProgress reports bytes moved. On the sending side it is per Peer and
	// counts the whole offer. On the receiving side it is per File, with
	// OverallDone and OverallTotal counting the whole transfer.
	EvProgress = "progress"
	// EvReceived reports one file arriving in a drop box: File, Path, Total.
	EvReceived = "received"
	// EvOpened reports an invitation opened, before connecting: Hint.
	EvOpened = "opened"
	// EvConnecting reports that the tunnel is being brought up.
	EvConnecting = "connecting"
	// EvManifest lists what the other side offers or accepts: Mode ("send"
	// means there are files to download, "receive" means it accepts
	// uploads), Files, TotalSize.
	EvManifest = "manifest"
	// EvStalled reports that nothing has crossed for a few seconds, though
	// the connection is still there. The next EvProgress says it goes on.
	EvStalled = "stalled"
	// EvReconnecting reports that the connection dropped and is being made
	// again, before each try. The next EvProgress says it goes on.
	EvReconnecting = "reconnecting"
	// EvSaved reports one downloaded file complete: File, Path.
	EvSaved = "saved"
	// EvUploaded reports one uploaded file complete: File.
	EvUploaded = "uploaded"
	// EvEnd is always the last event: Reason, and Message when it failed.
	EvEnd = "end"
)

// Reasons an EvEnd gives.
const (
	ReasonComplete    = "complete"
	ReasonExpired     = "expired"
	ReasonInterrupted = "interrupted"
	ReasonError       = "error"
)

// FileInfo is one file of an offer.
type FileInfo struct {
	Name string `json:"name"`
	Size uint64 `json:"size"`
}

// Event is one thing that happened. Which fields are set depends on Event;
// see the Ev constants. In JSON an absent number is zero and an absent string
// is empty.
type Event struct {
	Event string `json:"event"`

	Level   string `json:"level,omitempty"`
	Message string `json:"message,omitempty"`

	File         string `json:"file,omitempty"`
	Path         string `json:"path,omitempty"`
	Done         uint64 `json:"done,omitempty"`
	Total        uint64 `json:"total,omitempty"`
	OverallDone  uint64 `json:"overall_done,omitempty"`
	OverallTotal uint64 `json:"overall_total,omitempty"`

	Mode      string     `json:"mode,omitempty"`
	Files     []FileInfo `json:"files,omitempty"`
	TotalSize uint64     `json:"total_size,omitempty"`
	Hint      string     `json:"hint,omitempty"`

	Invitation string `json:"invitation,omitempty"`
	Kind       string `json:"kind,omitempty"`
	// ExpiresAt is when the sender stops serving, in Unix seconds.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// Recipients is how many people the invitation admits. Anyone is set
	// instead when it admits whoever holds it.
	Recipients int  `json:"recipients,omitempty"`
	Anyone     bool `json:"anyone,omitempty"`

	// Peer is a short label for one recipient, stable for the session.
	Peer  string `json:"peer,omitempty"`
	State string `json:"state,omitempty"`
	// PeersDone counts the recipients that have received everything.
	PeersDone int `json:"peers_done,omitempty"`

	Relay   []string `json:"relay,omitempty"`
	Node    string   `json:"node,omitempty"`
	Private bool     `json:"private,omitempty"`
	Hops    []string `json:"hops,omitempty"`
	Via     string   `json:"via,omitempty"`
	Broker  string   `json:"broker,omitempty"`

	Reason string `json:"reason,omitempty"`

	// Code, on an EvEnd that reports an error, names the kind of error for
	// a program that wants to do more than show Message: one of the Code
	// constants, or empty for an error of no particular kind.
	Code string `json:"code,omitempty"`
}

// Emit receives events. It is called from several goroutines, one call at a
// time, and should return quickly: a transfer waits for it.
type Emit func(Event)

// emitter serializes calls to an Emit and tolerates a nil one.
type emitter struct {
	mu sync.Mutex
	fn Emit
	// ended says the EvEnd has gone out.
	ended bool
}

func newEmitter(fn Emit) *emitter { return &emitter{fn: fn} }

// emit delivers ev, unless the end has been emitted already: the end is the
// last event of a run, whatever is still winding down behind it.
func (e *emitter) emit(ev Event) {
	if e.fn == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ended {
		return
	}
	if ev.Event == EvEnd {
		e.ended = true
	}
	e.fn(ev)
}

func (e *emitter) infof(format string, args ...any) {
	e.emit(Event{Event: EvLog, Level: "info", Message: fmt.Sprintf(format, args...)})
}

func (e *emitter) warnf(format string, args ...any) {
	e.emit(Event{Event: EvLog, Level: "warn", Message: fmt.Sprintf(format, args...)})
}

// logf adapts the emitter to the func the lower layers log through. Their
// warnings begin with "WARNING: ", which becomes the level.
func (e *emitter) logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	const mark = "WARNING: "
	if len(msg) >= len(mark) && msg[:len(mark)] == mark {
		e.emit(Event{Event: EvLog, Level: "warn", Message: msg[len(mark):]})
		return
	}
	e.emit(Event{Event: EvLog, Level: "info", Message: msg})
}

// end emits the final event for err and returns err.
func (e *emitter) end(reason string, err error) error {
	ev := Event{Event: EvEnd, Reason: reason}
	if err != nil {
		ev.Message, ev.Code = Message(err), CodeOf(err)
	}
	e.emit(ev)
	return err
}

// The kinds of error an EvEnd names in Code.
const (
	// CodeSetup: there is nowhere to rendezvous. No relay is named and no
	// registry gave a list of nodes.
	CodeSetup = "setup"
	// CodeRelay: the relay cannot be reached, so nobody could open an
	// invitation made with it.
	CodeRelay = "relay"
	// CodeInvitation: the invitation is not one, is incomplete, has been
	// used up, or has expired at the broker.
	CodeInvitation = "invitation"
	// CodeUnreachable: the other side did not answer. A sender that has
	// stopped looks exactly like this, by design.
	CodeUnreachable = "unreachable"
	// CodeLost: the connection dropped in the middle of a transfer and could
	// not be made again. What a download has fetched is kept.
	CodeLost = "lost"
	// CodeDropBox: the invitation accepts files and offers none; it was
	// opened to download from.
	CodeDropBox = "dropbox"
	// CodeOffer: the invitation offers files and accepts none; it was
	// opened to upload to.
	CodeOffer = "offer"
	// CodeUnclaimed: the invitation expired before everyone it was for had
	// finished.
	CodeUnclaimed = "unclaimed"
)

// codedError is an error of a kind a program can act on.
type codedError struct {
	code string
	err  error
}

func (e *codedError) Error() string { return e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

// withCode marks err as being of a kind. A nil err stays nil.
func withCode(code string, err error) error {
	if err == nil {
		return nil
	}
	return &codedError{code: code, err: err}
}

// CodeOf returns the kind of error err is, or "" if it is of none.
func CodeOf(err error) string {
	var c *codedError
	if errors.As(err, &c) {
		return c.code
	}
	return ""
}

// packagePrefix matches the name a package puts in front of its errors,
// which helps whoever reads the code and nobody who reads the screen.
var packagePrefix = regexp.MustCompile(`(^|: |\()(engine|invite|registry|transport|session|dropfs|hop|via|config|wire|desktop): `)

// Message phrases err for the person running the program: without the
// package names inside it, and with what to do about the failures that have
// one known cause.
func Message(err error) string {
	if err == nil {
		return ""
	}
	msg := packagePrefix.ReplaceAllString(err.Error(), "$1")
	var unknown x509.UnknownAuthorityError
	var verify *tls.CertificateVerificationError
	if errors.As(err, &unknown) || errors.As(err, &verify) {
		msg += ". If this is a node of your own with a certificate nobody else vouches for, " +
			"give its certificate with --ca, or save it with 'catdrop config set ca <file>'"
	}
	return msg
}

// peerLabel shortens a peer's tunnel address to something a person can tell
// apart at a glance. It is a digest, not a prefix, so the label reveals
// nothing of the peer's key.
func peerLabel(id transport.PeerID) string {
	if id == "" {
		return "unknown"
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:3])
}

// throttle lets one event through per interval for each key, plus any event
// the caller marks final, so progress is smooth to watch without costing
// more than the transfer it describes.
type throttle struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[string]time.Time
}

func newThrottle(interval time.Duration) *throttle {
	return &throttle{interval: interval, last: map[string]time.Time{}}
}

func (t *throttle) allow(key string, final bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if !final && now.Sub(t.last[key]) < t.interval {
		return false
	}
	t.last[key] = now
	return true
}

// progressInterval is how often a progress event is let through.
const progressInterval = 100 * time.Millisecond
