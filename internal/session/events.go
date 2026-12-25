package session

import (
	"fmt"

	"github.com/kirillleventcov/catdrop/internal/transport"
)

// EventKind says what a ServerEvent reports.
type EventKind int

const (
	// PeerAdmitted: a peer passed HELLO for the first time. A reconnect by
	// the same peer does not repeat it.
	PeerAdmitted EventKind = iota + 1

	// PeerProgress: bytes moved. In send mode Done is how many distinct bytes
	// of the whole offer this peer has been sent, across all its
	// connections, and Total is the manifest's total. In receive mode File
	// is the upload in flight and Done and Total are its bytes.
	PeerProgress

	// PeerDone: in send mode, this peer has now been sent every chunk of
	// every file; it fires once per peer. In receive mode, a connection that
	// delivered at least one file ended cleanly; it fires once per such
	// connection.
	PeerDone

	// Received: receive mode only. One upload finished: File is its
	// sanitised name, Path where it landed, Total its size.
	Received

	// PeerGone: the last connection from an admitted peer ended, for any
	// reason.
	// The peer may come back; a PeerAdmitted will not repeat if it does.
	PeerGone
)

func (k EventKind) String() string {
	switch k {
	case PeerAdmitted:
		return "PeerAdmitted"
	case PeerProgress:
		return "PeerProgress"
	case PeerDone:
		return "PeerDone"
	case Received:
		return "Received"
	case PeerGone:
		return "PeerGone"
	}
	return fmt.Sprintf("EventKind(%d)", int(k))
}

// ServerEvent is something a Server reports about one peer, through
// ServerConfig.OnEvent. Which fields are set depends on Kind.
type ServerEvent struct {
	Kind EventKind

	// Peer is who the event is about. It is empty when the transport could
	// not identify the connection; every such connection is accounted
	// together, because there is nothing to tell them apart by.
	Peer transport.PeerID

	// File is the slash-separated name involved, in receive mode.
	File string

	// Done and Total are byte counts; see each Kind.
	Done, Total uint64

	// Path is where a Received file landed.
	Path string
}
