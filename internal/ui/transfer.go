package ui

import (
	"strings"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
)

// Kinds of transfer, one per child command.
const (
	KindSend  = "send"
	KindInbox = "inbox"
	KindGet   = "get"
	KindPut   = "put"
)

// Phases a transfer moves through. Which ones a transfer visits depends on its
// kind; every transfer ends in PhaseEnded, except a download that turned out
// to be someone's inbox, which waits in PhaseDropBox for files to upload.
const (
	PhaseStarting   = "starting"   // the child is starting
	PhasePreparing  = "preparing"  // send: hashing the files
	PhaseSharing    = "sharing"    // send, inbox: the invitation is out
	PhaseOpening    = "opening"    // get, put: the invitation was read
	PhaseConnecting = "connecting" // get, put: bringing the tunnel up
	PhaseOffered    = "offered"    // get: the offer is known; waiting for the user
	PhaseReceiving  = "receiving"  // get: downloading
	PhaseUploading  = "uploading"  // put: uploading
	PhaseDropBox    = "dropbox"    // get: it is an inbox; waiting for files to put
	PhaseEnded      = "ended"
)

// Caps on what one transfer keeps, so that a peer offering a million files,
// or a drop box receiving them, cannot grow the server without bound.
const (
	maxFiles    = 5000
	maxLogs     = 300
	maxReceived = 1000
	maxSaved    = 1000
	maxPeers    = 256
)

// Transfer is everything the page shows about one transfer. It is built up
// from the child's events by apply; the server never invents progress.
//
// Every string in it that came from the other side (file names, the hint,
// error text) is the peer's choice, and the page renders it as text only.
type Transfer struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Phase   string `json:"phase"`
	Created int64  `json:"created"` // Unix milliseconds

	// What was asked for.
	Recipients int      `json:"recipients,omitempty"`
	Anyone     bool     `json:"anyone,omitempty"`
	Private    bool     `json:"private,omitempty"`
	ExpireSecs int64    `json:"expire_secs,omitempty"`
	Dir        string   `json:"dir,omitempty"`   // inbox folder, or where a download goes
	Paths      []string `json:"paths,omitempty"` // what send or put was given

	// Sending side.
	Hashing    *Progress `json:"hashing,omitempty"`
	OfferCount int       `json:"offer_count,omitempty"`
	TotalSize  uint64    `json:"total_size,omitempty"`
	Invitation string    `json:"invitation,omitempty"`
	InvKind    string    `json:"inv_kind,omitempty"`
	ExpiresAt  int64     `json:"expires_at,omitempty"` // Unix seconds
	Admits     int       `json:"admits,omitempty"`     // 0 with Anyone
	Peers      []*Peer   `json:"peers,omitempty"`
	PeersDone  int       `json:"peers_done,omitempty"`
	Received   []Arrival `json:"received,omitempty"`
	// ReceivedCount counts every file a drop box received, beyond what
	// Received keeps.
	ReceivedCount int `json:"received_count,omitempty"`

	Network *Network `json:"network,omitempty"`

	// Receiving side.
	Hint         string    `json:"hint,omitempty"`
	Mode         string    `json:"mode,omitempty"`
	Current      *Progress `json:"current,omitempty"`
	OverallDone  uint64    `json:"overall_done,omitempty"`
	OverallTotal uint64    `json:"overall_total,omitempty"`
	Saved        []Saved   `json:"saved,omitempty"`
	SavedCount   int       `json:"saved_count,omitempty"`
	Uploaded     int       `json:"uploaded,omitempty"`
	// Attempts counts how many times this invitation was opened, so the page
	// can say a later attempt resumed.
	Attempts int `json:"attempts,omitempty"`

	// Files is what is on offer (send, get) or being uploaded (put).
	Files     []engine.FileInfo `json:"files,omitempty"`
	FilesMore int               `json:"files_more,omitempty"`

	Logs     []LogLine `json:"logs,omitempty"`
	Warnings int       `json:"warnings,omitempty"`

	// Held says why nothing is moving, while a download or upload is under
	// way: "stalled", when nothing has crossed for a few seconds, or
	// "reconnecting", when the connection dropped and is being made again.
	Held string `json:"held,omitempty"`
	// Stopping is set once the user asked to stop and the child has not yet
	// gone.
	Stopping bool `json:"stopping,omitempty"`
	End      *End `json:"end,omitempty"`

	// rev is the server's change counter at this transfer's last change, so
	// that a page is sent only the transfers that changed.
	rev uint64
	// FilesRev changes whenever Files does. Files is sent only then, being
	// the one part that can be large, and a page replaces its list.
	FilesRev uint64 `json:"files_rev,omitempty"`
	// gen counts the children this transfer has had. A child's watcher acts
	// on the transfer only while it is the current one.
	gen int
	// autoAccept is the folder to accept a resumed download into without
	// asking again.
	autoAccept string

	// invitation is what the user pasted, kept here and never sent back to
	// the page: a get that turns out to be an inbox becomes a put with it,
	// and a stopped download is resumed with it.
	invitation string
	// sawEnd says the child reported its own end; if it exits without one,
	// the server writes the end from what it printed on stderr.
	sawEnd bool
	// stopRequested says the user asked to stop, so an exit without an end
	// event was the user's doing.
	stopRequested bool
}

// Progress is bytes through one file.
type Progress struct {
	File  string `json:"file,omitempty"`
	Done  uint64 `json:"done"`
	Total uint64 `json:"total"`
}

// Peer is one recipient of an offer, as the sender sees it.
type Peer struct {
	ID    string `json:"id"`
	N     int    `json:"n"`     // 1 for the first to connect, and so on
	State string `json:"state"` // connected, done, gone
	// File is what a drop box is receiving from this peer now.
	File  string `json:"file,omitempty"`
	Done  uint64 `json:"done"`
	Total uint64 `json:"total"`
	// Finished stays true once the peer has everything, even after it goes.
	Finished bool `json:"finished,omitempty"`
}

// Arrival is one file a drop box received.
type Arrival struct {
	File string `json:"file"`
	Path string `json:"path"`
	Size uint64 `json:"size"`
	Peer string `json:"peer,omitempty"`
	At   int64  `json:"at"`
}

// Saved is one downloaded file.
type Saved struct {
	File string `json:"file"`
	Path string `json:"path"`
}

// Network is how the transfer reaches its relay.
type Network struct {
	Relay   []string `json:"relay,omitempty"`
	Node    string   `json:"node,omitempty"`
	Private bool     `json:"private,omitempty"`
	Hops    []string `json:"hops,omitempty"`
	Via     string   `json:"via,omitempty"`
	Broker  string   `json:"broker,omitempty"`
}

// LogLine is one message from the child.
type LogLine struct {
	Level   string `json:"level"`
	Message string `json:"message"`
	At      int64  `json:"at"`
}

// End is how a transfer ended.
type End struct {
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
	// Problem classifies an error the page has particular advice for:
	// "setup" (nowhere to meet), "dropbox" (the invitation is an inbox),
	// "offer" (the invitation offers files), "unreachable", "invitation",
	// "relay", "lost" (the connection dropped halfway and stayed down).
	Problem string `json:"problem,omitempty"`
	At      int64  `json:"at"`
}

func nowMillis() int64 { return time.Now().UnixMilli() }

// apply folds one event from the child into the transfer.
func (t *Transfer) apply(ev engine.Event) {
	switch ev.Event {
	case engine.EvLog:
		t.log(ev.Level, ev.Message)

	case engine.EvHashing:
		t.Phase = PhasePreparing
		t.Hashing = &Progress{File: ev.File, Done: ev.Done, Total: ev.Total}

	case engine.EvOffer:
		t.Phase = PhasePreparing
		t.Hashing = nil
		t.OfferCount = len(ev.Files)
		t.TotalSize = ev.TotalSize
		t.setFiles(ev.Files)

	case engine.EvNetwork:
		t.Network = &Network{Relay: ev.Relay, Node: ev.Node, Private: ev.Private, Hops: ev.Hops, Via: ev.Via, Broker: ev.Broker}

	case engine.EvInvitation:
		t.Phase = PhaseSharing
		t.Invitation = ev.Invitation
		t.InvKind = ev.Kind
		t.ExpiresAt = ev.ExpiresAt
		t.Admits = ev.Recipients
		t.Anyone = ev.Anyone

	case engine.EvPeer:
		p := t.peer(ev.Peer)
		if p == nil {
			break
		}
		switch ev.State {
		case "done":
			p.Finished = true
			p.State = "done"
			if p.Total > 0 {
				p.Done = p.Total
			}
		case "gone":
			p.State = "gone"
		default:
			p.State = ev.State
		}
		if ev.PeersDone > t.PeersDone {
			t.PeersDone = ev.PeersDone
		}

	case engine.EvProgress:
		if t.Kind == KindSend || t.Kind == KindInbox {
			if p := t.peer(ev.Peer); p != nil {
				p.Done, p.Total = ev.Done, ev.Total
				p.File = ev.File
				if p.State == "" || p.State == "gone" {
					p.State = "connected"
				}
			}
			break
		}
		t.Held = ""
		t.Current = &Progress{File: ev.File, Done: ev.Done, Total: ev.Total}
		t.OverallDone, t.OverallTotal = ev.OverallDone, ev.OverallTotal

	case engine.EvStalled, engine.EvReconnecting:
		t.Held = ev.Event

	case engine.EvReceived:
		t.ReceivedCount++
		t.Received = append(t.Received, Arrival{File: ev.File, Path: ev.Path, Size: ev.Total, Peer: ev.Peer, At: nowMillis()})
		if len(t.Received) > maxReceived {
			t.Received = t.Received[len(t.Received)-maxReceived:]
		}

	case engine.EvOpened:
		t.Phase = PhaseOpening
		t.Hint = ev.Hint

	case engine.EvConnecting:
		t.Phase = PhaseConnecting

	case engine.EvManifest:
		t.Mode = ev.Mode
		if t.Kind == KindPut {
			t.Phase = PhaseUploading
			break
		}
		t.Phase = PhaseOffered
		t.OfferCount = len(ev.Files)
		t.TotalSize = ev.TotalSize
		t.OverallTotal = ev.TotalSize
		t.setFiles(ev.Files)

	case engine.EvSaved:
		t.SavedCount++
		if len(t.Saved) < maxSaved {
			t.Saved = append(t.Saved, Saved{File: ev.File, Path: ev.Path})
		}

	case engine.EvUploaded:
		t.Uploaded++

	case engine.EvEnd:
		t.sawEnd = true
		t.finish(ev.Reason, ev.Message, ev.Code)
	}
}

// finish records the end of the transfer, recognising the errors the page
// has particular advice for.
func (t *Transfer) finish(reason, message, code string) {
	t.Phase = PhaseEnded
	t.Stopping = false
	t.Held = ""
	t.Hashing = nil
	e := &End{Reason: reason, Message: message, At: nowMillis()}
	if reason == engine.ReasonError {
		// The engine names the kind of error. A child that died before it
		// could, with only its last words on stderr, is read by classify.
		if e.Problem = code; code == "" {
			e.Problem = classify(message)
		}
	}
	if t.Kind == KindGet && e.Problem == "dropbox" {
		// Not a failure: the invitation wants files from this side.
		t.Phase = PhaseDropBox
		e = nil
	}
	t.End = e
}

// classify recognises an error message the page can explain better than the
// engine, whose words are written for the command line.
func classify(msg string) string {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "there is no relay to use"),
		strings.Contains(m, "no registry of public nodes is configured"),
		strings.Contains(m, "no registry gave a list of nodes"):
		return "setup"
	case strings.Contains(m, "is a drop box"):
		return "dropbox"
	case strings.Contains(m, "offers files and accepts none"):
		return "offer"
	case strings.Contains(m, "invitation") && (strings.Contains(m, "not found") || strings.Contains(m, "invalid") ||
		strings.Contains(m, "malformed") || strings.Contains(m, "decode") || strings.Contains(m, "unknown")),
		strings.Contains(m, "404"):
		return "invitation"
	case strings.Contains(m, "deadline exceeded"), strings.Contains(m, "timed out"), strings.Contains(m, "timeout"),
		strings.Contains(m, "connection refused"), strings.Contains(m, "no route to host"):
		return "unreachable"
	}
	return ""
}

func (t *Transfer) log(level, msg string) {
	if level != "warn" {
		level = "info"
	} else {
		t.Warnings++
	}
	t.Logs = append(t.Logs, LogLine{Level: level, Message: msg, At: nowMillis()})
	if len(t.Logs) > maxLogs {
		// Keep warnings in preference to information when trimming.
		drop := len(t.Logs) - maxLogs
		kept := t.Logs[:0]
		for _, l := range t.Logs {
			if drop > 0 && l.Level != "warn" {
				drop--
				continue
			}
			kept = append(kept, l)
		}
		if len(kept) > maxLogs {
			kept = kept[len(kept)-maxLogs:]
		}
		t.Logs = kept
	}
}

func (t *Transfer) setFiles(files []engine.FileInfo) {
	t.FilesMore = 0
	if len(files) > maxFiles {
		t.FilesMore = len(files) - maxFiles
		files = files[:maxFiles]
	}
	t.Files = files
	t.FilesRev++
}

// peer returns the recipient with this label, adding it if new.
func (t *Transfer) peer(id string) *Peer {
	if id == "" {
		return nil
	}
	for _, p := range t.Peers {
		if p.ID == id {
			return p
		}
	}
	if len(t.Peers) >= maxPeers {
		return nil
	}
	p := &Peer{ID: id, N: len(t.Peers) + 1}
	t.Peers = append(t.Peers, p)
	return p
}

// active reports whether the transfer still has a child running.
func (t *Transfer) active() bool {
	return t.Phase != PhaseEnded && t.Phase != PhaseDropBox
}

// clone returns a copy that can be encoded without holding the lock. Files is
// shared, because it is only ever replaced, never changed in place.
func (t *Transfer) clone(withFiles bool) *Transfer {
	c := *t
	if !withFiles {
		c.Files = nil
		c.FilesMore = 0
	}
	c.Peers = make([]*Peer, len(t.Peers))
	for i, p := range t.Peers {
		cp := *p
		c.Peers[i] = &cp
	}
	if t.Hashing != nil {
		h := *t.Hashing
		c.Hashing = &h
	}
	if t.Current != nil {
		cur := *t.Current
		c.Current = &cur
	}
	if t.End != nil {
		e := *t.End
		c.End = &e
	}
	c.Logs = append([]LogLine(nil), t.Logs...)
	c.Received = append([]Arrival(nil), t.Received...)
	c.Saved = append([]Saved(nil), t.Saved...)
	return &c
}
