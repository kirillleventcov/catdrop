//go:build !js

package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/kirillleventcov/catdrop/internal/invite"
	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// dialTimeout bounds bringing the tunnel up. The handshake retries inside it,
// because early attempts are lost while the relay connection comes up.
const dialTimeout = 60 * time.Second

// OpenOptions configures Receive and Put.
type OpenOptions struct {
	// Invitation is what the sender handed over: a link, with everything
	// after its '#', or a catdrop1_ string.
	Invitation string

	// Network says what to hide. The relay comes from the invitation.
	Network Network

	// IdentityFile is where this client's persistent identity is kept; ""
	// means DefaultIdentityPath. It is created on first use.
	IdentityFile string

	// Ephemeral uses a throwaway identity and keeps no copy of a fetched
	// invitation. A reconnect is then a stranger to a sender that has bound
	// its invitation, so an interrupted transfer cannot be resumed.
	Ephemeral bool

	// Verbose enables the tunnel's own logging, which writes peer keys and
	// IP addresses into log events.
	Verbose bool

	// Emit receives the events.
	Emit Emit
}

// errWrongMode steers someone who used the wrong verb.
var (
	errIsDropBox = withCode(CodeDropBox, errors.New("this invitation is a drop box: it accepts files and offers none. Send it some with 'catdrop put'"))
	errIsOffer   = withCode(CodeOffer, errors.New("this invitation offers files and accepts none. Download them with 'catdrop get'"))
)

// door is an invitation that has been opened, with all it takes to connect to
// whoever gave it out, as often as that is needed.
type door struct {
	o       OpenOptions
	payload *invite.Payload
	secret  [wire.SecretSize]byte
	id      *transport.ClientIdentity
	// forget drops the kept copy of a link's invitation, once the transfer
	// it was kept for has finished.
	forget func()
}

// opened is a connected session with the other side's manifest in hand.
type opened struct {
	sc       *session.Client
	cl       transport.Client
	manifest *wire.Manifest
}

func (s *opened) close() {
	s.sc.Close()
	s.cl.Close()
}

// knock resolves the invitation and settles how this client goes about using
// it. Nobody has been contacted but the broker, if there is one.
func knock(ctx context.Context, o OpenOptions, em *emitter) (*door, error) {
	rn, err := o.Network.forRecipient(ctx, o.Invitation, em)
	if err != nil {
		return nil, err
	}
	p, forget, err := resolve(ctx, o.Invitation, rn.httpClient(), invitationCache(o.Ephemeral), em)
	if err != nil {
		return nil, withCode(CodeInvitation, err)
	}
	em.emit(Event{Event: EvOpened, Hint: p.Hint})

	secret, err := invite.DecodeSecret(p.SessionSecret)
	if err != nil {
		return nil, err
	}
	token := transport.Token(p.Token)
	if err := rn.settle(token, em); err != nil {
		return nil, err
	}

	// A throwaway identity still lasts for as long as this does: the sender
	// knows the client by it when a dropped connection is made again.
	id := transport.NewClientIdentity()
	if !o.Ephemeral {
		path := o.IdentityFile
		if path == "" {
			path = DefaultIdentityPath()
		}
		var created bool
		if id, created, err = LoadOrCreateIdentity(path); err != nil {
			return nil, err
		}
		if created {
			em.infof("created a new client identity at %s", path)
		}
	}
	// Behind a proxy or hops the relay no longer sees this machine's address,
	// but it would still see the same key in every session. So present one
	// derived for this invitation, unless the sender admits only the
	// persistent key. The test is the route's kind, not the hops in use right
	// now, so that the key is the same on every reconnect and resume works.
	if !o.Ephemeral && rn.route.routed {
		if p.Allowlisted {
			em.infof("the sender bound this invitation to this client's own key, " +
				"so the relay can tell this session has the same recipient as others that use it")
		} else if id, err = id.ForInvitation(token, secret[:]); err != nil {
			return nil, err
		}
	}

	if o.Verbose {
		em.warnf("verbose logging writes peer public keys and IP addresses")
	}
	return &door{o: o, payload: p, secret: secret, id: id, forget: forget}, nil
}

// connect brings up the tunnel, giving that as long as timeout, and fetches
// the manifest.
func (d *door) connect(ctx context.Context, timeout time.Duration, em *emitter) (*opened, error) {
	cl, err := transport.NewClient(transport.ClientOptions{
		Token:    transport.Token(d.payload.Token),
		Identity: d.id,
		Verbose:  d.o.Verbose,
		Logf:     verboseLogf(d.o.Verbose, em),
	})
	if err != nil {
		return nil, err
	}

	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := cl.Dial(dctx, d.payload.Port)
	if err != nil {
		cl.Close()
		if ctx.Err() != nil {
			return nil, err
		}
		// A sender that has stopped, an invitation taken by someone else
		// and a network in the way all look the same from here, which is
		// what keeps a stranger from telling them apart.
		return nil, withCode(CodeUnreachable, fmt.Errorf("the other side did not answer: it may have stopped, "+
			"the invitation may belong to someone else by now, or the network is in the way (%w)", err))
	}

	// The key the tunnel actually uses, ephemeral or not: without it in HELLO
	// the sender cannot lock its transport to this client, and anyone else
	// holding the invitation could still complete a handshake.
	sc, err := session.NewClient(session.ClientConfig{
		Conn:    conn,
		Secret:  d.secret,
		PeerKey: cl.PeerKey(),
		Logf:    em.logf,
	})
	if err != nil {
		conn.Close()
		cl.Close()
		return nil, hungUp(err)
	}
	m, err := sc.Manifest()
	if err != nil {
		sc.Close()
		cl.Close()
		return nil, hungUp(err)
	}
	return &opened{sc: sc, cl: cl, manifest: m}, nil
}

// hungUp puts into words that the other side answered only to close the
// connection, which is what one does that is stopping.
func hungUp(err error) error {
	if !session.HungUp(err) {
		return err
	}
	return withCode(CodeUnreachable, fmt.Errorf("the other side closed the connection at once, so it is most likely stopping (%w)", err))
}

// finish turns how a recipient's transfer went into the final event.
func finish(ctx context.Context, em *emitter, err error, interrupted string) error {
	switch {
	case err == nil:
		return em.end(ReasonComplete, nil)
	case errors.Is(err, errDeclined):
		em.emit(Event{Event: EvEnd, Reason: ReasonInterrupted, Message: "cancelled"})
		return err
	case ctx.Err() != nil:
		em.emit(Event{Event: EvEnd, Reason: ReasonInterrupted, Message: interrupted})
		return ctx.Err()
	default:
		return em.end(ReasonError, err)
	}
}

// errDeclined is returned by Receive when the caller's Decide said no.
var errDeclined = errors.New("cancelled")

// IsDeclined reports whether err is Receive's answer to a Decide that said
// no, which is the caller's own choice and not a failure.
func IsDeclined(err error) bool { return errors.Is(err, errDeclined) }

// Decide is asked, once the sender's offer is known, whether to download it
// and where to. It may take as long as a person takes; returning ok false
// declines. It should return promptly once ctx is done.
type Decide func(ctx context.Context, offer []FileInfo, total uint64) (dir string, ok bool)

// Receive opens an invitation and downloads everything it offers.
//
// It reports what happens through o.Emit, ending with an EvEnd. Cancelling
// ctx stops a download promptly and keeps what has arrived, so that opening
// the same invitation again resumes it while the sender is still running.
func Receive(ctx context.Context, o OpenOptions, decide Decide) error {
	em := newEmitter(o.Emit)
	err := receive(ctx, o, decide, em)
	return finish(ctx, em, err, "interrupted; what arrived is kept, and opening the same invitation "+
		"again resumes it while the sender is still running")
}

func receive(ctx context.Context, o OpenOptions, decide Decide, em *emitter) error {
	d, err := knock(ctx, o, em)
	if err != nil {
		return err
	}
	em.emit(Event{Event: EvConnecting})
	s, err := d.connect(ctx, dialTimeout, em)
	if err != nil {
		return err
	}
	c := &carrier{d: d, s: s, em: em}
	defer c.close()

	m := s.manifest
	if m.Mode != wire.ModeSend {
		return errIsDropBox
	}
	if len(m.Files) == 0 {
		return errors.New("the sender is offering no files")
	}
	offer := fileInfos(m)
	em.emit(Event{Event: EvManifest, Mode: string(m.Mode), Files: offer, TotalSize: m.TotalSize})

	dir, ok := decide(ctx, offer, m.TotalSize)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ok {
		return errDeclined
	}

	c.total = m.TotalSize
	next := 0
	err = c.carry(ctx, func(s *opened) error {
		for next < len(m.Files) {
			// A file that was cut short goes on from what is on disk.
			path, err := s.sc.Download(ctx, m, next, dir)
			if err != nil {
				return err
			}
			c.through(m.Files[next].Size)
			em.emit(Event{Event: EvSaved, File: m.Files[next].Name, Path: path})
			next++
		}
		// Tell the sender, who is waiting to hear it and has no other way to
		// know: what it sent may not have arrived, and what was already here
		// from an earlier attempt it never sent at all.
		s.sc.Done()
		return nil
	})
	if CodeOf(err) == CodeLost {
		return withCode(CodeLost, fmt.Errorf("%w. What arrived is kept: opening this invitation again goes on "+
			"from there if the sender is still running, and so does a new one for the same files, saved to the same folder", err))
	}
	if err != nil {
		return err
	}
	d.forget()
	return nil
}

// Put opens a drop box's invitation and uploads the files and directories at
// paths into it. A directory is sent with its structure.
//
// It reports what happens through o.Emit, ending with an EvEnd. A receiver
// discards a file whose upload was interrupted.
func Put(ctx context.Context, o OpenOptions, paths []string) error {
	em := newEmitter(o.Emit)
	err := put(ctx, o, paths, em)
	return finish(ctx, em, err, "interrupted; the receiver discards a file that was cut short")
}

func put(ctx context.Context, o OpenOptions, paths []string, em *emitter) error {
	// Read the disk before touching the network, so a bad path fails before
	// the invitation is spent.
	uploads, total, err := listUploads(paths, em)
	if err != nil {
		return err
	}

	d, err := knock(ctx, o, em)
	if err != nil {
		return err
	}
	em.emit(Event{Event: EvConnecting})
	s, err := d.connect(ctx, dialTimeout, em)
	if err != nil {
		return err
	}
	c := &carrier{d: d, s: s, em: em, total: total}
	defer c.close()
	if s.manifest.Mode != wire.ModeReceive {
		return errIsOffer
	}
	em.emit(Event{Event: EvManifest, Mode: string(s.manifest.Mode)})

	next := 0
	err = c.carry(ctx, func(s *opened) error {
		for next < len(uploads) {
			// A receiver keeps a whole file or none of it, so one that was
			// cut short is sent again from its start.
			u := uploads[next]
			if err := s.sc.Upload(ctx, u.path, u.name); err != nil {
				return err
			}
			c.through(u.size)
			em.emit(Event{Event: EvUploaded, File: u.name})
			next++
		}
		s.sc.Done()
		return nil
	})
	if err != nil {
		return err
	}
	d.forget()
	return nil
}

// upload is one local file to send, and the name to send it under.
type upload struct {
	path string
	name string // slash-separated, relative
	size uint64
}

// listUploads expands paths into the regular files to send. A file is sent
// under its own name; a file inside a directory that was named is sent under
// that directory's name and its path within it. Symbolic links and anything
// else that is not a regular file are left out, and said to be.
func listUploads(paths []string, em *emitter) ([]upload, uint64, error) {
	if len(paths) == 0 {
		return nil, 0, errors.New("no files given")
	}
	var out []upload
	seen := map[string]string{}
	add := func(path, name string, size int64) error {
		if other, dup := seen[name]; dup {
			return fmt.Errorf("%s and %s would both be sent as %q; rename one", other, path, name)
		}
		seen[name] = path
		out = append(out, upload{path: path, name: name, size: uint64(size)})
		return nil
	}
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, 0, err
		}
		if !fi.IsDir() {
			if !fi.Mode().IsRegular() {
				return nil, 0, fmt.Errorf("%s is not a regular file", p)
			}
			if err := add(p, fi.Name(), fi.Size()); err != nil {
				return nil, 0, err
			}
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, 0, err
		}
		root := filepath.Base(abs)
		// A link to a folder, named outright, is the folder it points to;
		// links met inside are still left out. The walk below would not
		// step through one given as its starting point.
		if abs, err = filepath.EvalSymlinks(abs); err != nil {
			return nil, 0, err
		}
		before := len(out)
		err = filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				em.warnf("leaving out %s: it is not a regular file", path)
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(abs, path)
			if err != nil {
				return err
			}
			return add(path, root+"/"+filepath.ToSlash(rel), info.Size())
		})
		if err != nil {
			return nil, 0, err
		}
		if len(out) == before {
			return nil, 0, fmt.Errorf("%s holds no files to send", p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	var total uint64
	for _, u := range out {
		total += u.size
	}
	return out, total, nil
}
