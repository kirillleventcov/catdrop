//go:build !js

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/human"
	"github.com/kirillleventcov/catdrop/internal/invite"
	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// drainTimeout bounds the wait for peers to acknowledge the final FIN.
//
// The whole TCP stack runs in this process, so exiting right after closing a
// connection can discard the FIN before it is transmitted and leave the
// recipient waiting for an EOF that never arrives. The bound is there in case
// the peer is simply gone.
const drainTimeout = 10 * time.Second

// DefaultPort is the TCP port served inside the tunnel.
const DefaultPort = 8080

// DefaultExpire is how long an invitation lives when nothing else is said.
const DefaultExpire = 30 * time.Minute

// ShareOptions configures Share.
type ShareOptions struct {
	// Paths are the files and directories to offer. Leave it empty and set
	// ReceiveDir to run a drop box instead.
	Paths []string

	// ReceiveDir makes this a drop box: whoever holds the invitation can put
	// files into this directory, and nothing else. It is created if missing.
	ReceiveDir string

	// Recipients is how many people the invitation admits. The first that
	// many to open it are the only ones it will ever serve; 0 admits anyone
	// who holds it.
	Recipients int

	// Allow lists recipient public keys to admit from the very first
	// handshake, and nobody else. It replaces Recipients.
	Allow []string

	// Expire is how long to serve. The invitation dies with this call
	// whatever else happens, so it must be positive.
	Expire time.Duration

	// Keep carries on serving after everyone the invitation admits has
	// received everything, until Expire or ctx ends it. Without it Share
	// returns as soon as they have. An invitation for anyone never finishes
	// that way, and is served until Expire regardless.
	Keep bool

	// Hint is a short description the recipient sees before connecting. If
	// empty, one is made from the file count and size.
	Hint string

	// Port is the TCP port served inside the tunnel; 0 means DefaultPort.
	Port uint16

	// SavedIdentity is a path to a saved tailcat keyfile to serve under,
	// instead of a fresh key. The address it produces is the same on every
	// run, so this is for callers who have understood what that costs.
	SavedIdentity string

	// LinkTTL is how long a broker keeps a short link; 0 means Expire.
	LinkTTL time.Duration

	// Network says where to rendezvous and what to hide.
	Network Network

	// Verbose enables the tunnel's own logging, which writes peer keys and
	// IP addresses into log events.
	Verbose bool

	// Emit receives the events.
	Emit Emit
}

// Share offers files, or runs a drop box, until the transfer completes, the
// invitation expires, or ctx is cancelled. It reports what happens through
// o.Emit, ending with an EvEnd, and returns the error that ended it, if one
// did.
//
// The invitation it emits stops working when Share returns. That is the real
// revocation: a token has no expiry and cannot be withdrawn, so Expire and
// the end of this call are what bound it.
func Share(ctx context.Context, o ShareOptions) error {
	em := newEmitter(o.Emit)
	reason, err := share(ctx, o, em)
	switch {
	case errors.Is(err, ErrUnclaimed):
		// Expiry is how this ends when nobody comes; the reason says
		// which end it was, and the error that it was not the hoped one.
		em.emit(Event{Event: EvEnd, Reason: ReasonExpired, Message: Message(err), Code: CodeUnclaimed})
		return err
	case err != nil:
		reason = ReasonError
		if ctx.Err() != nil {
			reason = ReasonInterrupted
		}
	}
	return em.end(reason, err)
}

// ErrUnclaimed is what Share returns when an invitation for a set number of
// people expired before that many had finished. An invitation for anyone
// expiring is no error: it has no other way to end.
var ErrUnclaimed = errors.New("the invitation expired before everyone it was for had finished")

func share(ctx context.Context, o ShareOptions, em *emitter) (reason string, err error) {
	if o.Expire <= 0 {
		return "", errors.New("the expiry must be positive: it is the only bound on how long the invitation lives")
	}
	if o.Recipients < 0 {
		return "", errors.New("the number of recipients cannot be negative")
	}
	port := o.Port
	if port == 0 {
		port = DefaultPort
	}
	allowed, err := parseAllowed(o.Allow)
	if err != nil {
		return "", err
	}

	// Build what is on offer before starting anything, so a bad path fails
	// before a token exists.
	var (
		manifest *wire.Manifest
		sources  []dropfs.Source
	)
	if o.ReceiveDir != "" {
		if len(o.Paths) > 0 {
			return "", errors.New("a drop box takes no files to offer")
		}
		if err := os.MkdirAll(o.ReceiveDir, 0o700); err != nil {
			return "", err
		}
		manifest = dropfs.ReceiveManifest()
	} else {
		if len(o.Paths) == 0 {
			return "", errors.New("no files given")
		}
		// Reading every byte of a large offer takes minutes. Find out
		// first whether there is anywhere to offer it.
		if !o.Network.hasRelay() && o.SavedIdentity == "" {
			return "", errNoRelay
		}
		hashing := newThrottle(progressInterval)
		type built struct {
			manifest *wire.Manifest
			sources  []dropfs.Source
			err      error
		}
		ch := make(chan built, 1)
		// In a goroutine, so that an interruption is answered at once. The
		// hashing it leaves behind ends with the process.
		go func() {
			var b built
			b.manifest, b.sources, b.err = dropfs.BuildManifest(o.Paths, dropfs.BuildOptions{
				OnSkip: func(path, reason string) { em.warnf("leaving out %s: it is a %s", path, reason) },
				OnHash: func(name string, done, total uint64) {
					if ctx.Err() == nil && hashing.allow(name, done == total) {
						em.emit(Event{Event: EvHashing, File: name, Done: done, Total: total})
					}
				},
			})
			ch <- b
		}()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case b := <-ch:
			if manifest, sources, err = b.manifest, b.sources, b.err; err != nil {
				return "", err
			}
		}
		em.emit(Event{Event: EvOffer, Mode: string(manifest.Mode), Files: fileInfos(manifest), TotalSize: manifest.TotalSize})
	}

	var saved *transport.Identity
	if o.SavedIdentity != "" {
		em.warnf("using a saved key. This address is reused across runs, " +
			"so anyone holding an older invitation can reach this process.")
		if saved, err = transport.LoadIdentity(o.SavedIdentity); err != nil {
			return "", err
		}
	}
	sn, err := o.Network.forSender(ctx, em, saved)
	if err != nil {
		return "", err
	}

	if o.Verbose {
		em.warnf("verbose logging writes peer public keys and IP addresses. " +
			"Do not capture this into a log you keep.")
	}
	lis, err := transport.Listen(transport.ListenOptions{
		Identity:       sn.identity,
		Port:           port,
		AllowedClients: allowed,
		Verbose:        o.Verbose,
		Logf:           verboseLogf(o.Verbose, em),
	})
	if err != nil {
		return "", err
	}
	defer lis.Close()

	relays := sn.identity.RelayHosts()
	if sn.node != "" {
		em.infof("meeting the other side at %s (public node %s)", strings.Join(relays, ", "), sn.node)
	} else {
		em.infof("meeting the other side at %s", strings.Join(relays, ", "))
	}
	netEv := Event{Event: EvNetwork, Relay: relays, Node: sn.node, Private: sn.route.relayOnly,
		Hops: sn.route.currentHops(), Broker: sn.broker}
	if sn.route.proxy != nil {
		netEv.Via = sn.route.proxy.String()
	}
	em.emit(netEv)
	relayUp := make(chan error, 1)
	go func() { relayUp <- sn.identity.CheckRelay(ctx) }()

	secret, err := invite.NewSecret()
	if err != nil {
		return "", err
	}

	// admits is how many people the invitation serves. Keys allowed in
	// advance bound it already, at the transport, so the session layer has
	// nothing to count.
	admits, sessionLimit := o.Recipients, o.Recipients
	linkUses := admits
	if len(allowed) > 0 {
		admits, sessionLimit, linkUses = len(allowed), 0, maxBrokerUses
	}

	sctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	complete := make(chan struct{})
	var (
		mu        sync.Mutex
		peersDone int
		finished  bool
	)
	progress := newThrottle(progressInterval)
	onEvent := func(ev session.ServerEvent) {
		label := peerLabel(ev.Peer)
		switch ev.Kind {
		case session.PeerAdmitted:
			em.emit(Event{Event: EvPeer, Peer: label, State: "connected"})
		case session.PeerProgress:
			if progress.allow(label+"\x00"+ev.File, ev.Done == ev.Total) {
				em.emit(Event{Event: EvProgress, Peer: label, File: ev.File, Done: ev.Done, Total: ev.Total})
			}
		case session.Received:
			em.emit(Event{Event: EvReceived, Peer: label, File: ev.File, Path: ev.Path, Total: ev.Total})
		case session.PeerGone:
			em.emit(Event{Event: EvPeer, Peer: label, State: "gone"})
		case session.PeerDone:
			mu.Lock()
			peersDone++
			n := peersDone
			// Done when everyone the invitation is for has finished:
			// has all of an offer, or has left their files in a drop
			// box. An invitation for anyone never is.
			all := admits > 0 && n >= admits
			fire := all && !finished
			if fire {
				finished = true
			}
			mu.Unlock()

			em.emit(Event{Event: EvPeer, Peer: label, State: "done", PeersDone: n})
			if !fire {
				return
			}
			if o.Keep {
				em.infof("transfer complete; still serving until the invitation expires")
				return
			}
			close(complete)
		}
	}

	srv, err := session.NewServer(session.ServerConfig{
		Listener:   lis,
		Secret:     secret,
		Manifest:   manifest,
		Sources:    sources,
		OutDir:     o.ReceiveDir,
		Recipients: sessionLimit,
		Logf:       em.logf,
		OnEvent:    onEvent,
	})
	if err != nil {
		return "", err
	}

	hint := o.Hint
	if hint == "" && manifest.Mode == wire.ModeSend {
		hint = fmt.Sprintf("%s, %s", human.Count(len(manifest.Files), "file"), human.Bytes(manifest.TotalSize))
	}
	ttl := o.LinkTTL
	if ttl <= 0 {
		ttl = o.Expire
	}
	// Publish the invitation only once the server is accepting, and could be
	// reached to do it.
	if err := <-relayUp; err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", withCode(CodeRelay, fmt.Errorf("cannot reach the relay at %s, so nobody could open an invitation: %w",
			strings.Join(relays, ", "), err))
	}
	pub, err := publish(ctx, publishOptions{
		payload: &invite.Payload{
			V:             invite.Version,
			Token:         string(lis.Token()),
			SessionSecret: invite.EncodeSecret(secret),
			Port:          port,
			Hint:          hint,
			// Tells a recipient behind a proxy to present its persistent
			// key, the one Allow names, instead of one derived for this
			// invitation.
			Allowlisted: len(allowed) > 0,
		},
		broker: sn.broker,
		hc:     sn.route.httpClient(),
		ttl:    ttl,
		// How many times the link can be fetched. For named recipients
		// the link is not what keeps others out, their keys are, so it
		// gets as many uses as a broker allows: a stranger who came by
		// it cannot spend the one use the real recipient needed.
		recipients: linkUses,
		em:         em,
	})
	if err != nil {
		return "", err
	}
	if pub.cancel != nil {
		defer pub.cancel()
	}
	expires := time.Now().Add(o.Expire)
	em.emit(Event{Event: EvInvitation, Invitation: pub.text, Kind: pub.kind,
		ExpiresAt: expires.Unix(), Recipients: admits, Anyone: admits == 0, Mode: string(manifest.Mode)})

	go func() {
		if err := srv.Serve(sctx); err != nil && sctx.Err() == nil {
			em.warnf("serving stopped: %v", err)
		}
	}()

	expire := time.NewTimer(o.Expire)
	defer expire.Stop()
	select {
	case <-ctx.Done():
		reason = ReasonInterrupted
	case <-expire.C:
		reason = ReasonExpired
		mu.Lock()
		short := admits > 0 && peersDone < admits && !finished
		got := peersDone
		mu.Unlock()
		if short {
			err = fmt.Errorf("%w: %d of %d did", ErrUnclaimed, got, admits)
		}
	case <-complete:
		reason = ReasonComplete
	}

	// Drain before tearing anything down, so an in-flight transfer ends with
	// a clean EOF on the recipient's side rather than a hang.
	dctx, dcancel := context.WithTimeout(context.Background(), drainTimeout)
	defer dcancel()
	lis.Drain(dctx)
	cancel()
	return reason, err
}

// verboseLogf returns where the transport's own messages go. They name peers
// by tunnel address and repeat what the session layer already reports in
// plainer words, so they are shown only when asked for.
func verboseLogf(verbose bool, em *emitter) func(string, ...any) {
	if !verbose {
		return nil
	}
	return em.logf
}

func parseAllowed(keys []string) ([]transport.PeerKey, error) {
	var out []transport.PeerKey
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		pk := transport.PeerKey(k)
		if _, err := pk.Raw(); err != nil {
			return nil, fmt.Errorf("allowed key %q: %w", k, err)
		}
		out = append(out, pk)
	}
	return out, nil
}

func fileInfos(m *wire.Manifest) []FileInfo {
	out := make([]FileInfo, len(m.Files))
	for i := range m.Files {
		out[i] = FileInfo{Name: m.Files[i].Name, Size: m.Files[i].Size}
	}
	return out
}
