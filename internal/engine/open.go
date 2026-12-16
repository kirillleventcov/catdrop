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

// opened is a connected session with the other side's manifest in hand.
type opened struct {
	sc       *session.Client
	cl       transport.Client
	manifest *wire.Manifest
	// forget drops the kept copy of a link's invitation, once the transfer
	// it was kept for has finished.
	forget func()
}

func (s *opened) close() {
	s.sc.Close()
	s.cl.Close()
}

// open resolves the invitation, brings up the tunnel and fetches the
// manifest.
func open(ctx context.Context, o OpenOptions, em *emitter) (*opened, error) {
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

	var id *transport.ClientIdentity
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
	if id != nil && rn.route.routed {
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
	cl, err := transport.NewClient(transport.ClientOptions{
		Token:    token,
		Identity: id,
		Verbose:  o.Verbose,
		Logf:     verboseLogf(o.Verbose, em),
	})
	if err != nil {
		return nil, err
	}

	em.emit(Event{Event: EvConnecting})
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := cl.Dial(dctx, p.Port)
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
		Secret:  secret,
		PeerKey: cl.PeerKey(),
		Logf:    em.logf,
	})
	if err != nil {
		conn.Close()
		cl.Close()
		return nil, err
	}
	m, err := sc.Manifest()
	if err != nil {
		sc.Close()
		cl.Close()
		return nil, err
	}
	return &opened{sc: sc, cl: cl, manifest: m, forget: forget}, nil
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
	s, err := open(ctx, o, em)
	if err != nil {
		return err
	}
	defer s.close()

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

	// before is the bytes of the files already finished, so that progress
	// through one file can be reported as progress through the whole offer.
	var before uint64
	throttle := newThrottle(progressInterval)
	s.sc.SetProgress(func(file string, done, total uint64) {
		if throttle.allow(file, done == total) {
			em.emit(Event{Event: EvProgress, File: file, Done: done, Total: total,
				OverallDone: before + done, OverallTotal: m.TotalSize})
		}
	})
	for i := range m.Files {
		path, err := s.sc.Download(ctx, m, i, dir)
		if err != nil {
			return err
		}
		before += m.Files[i].Size
		em.emit(Event{Event: EvSaved, File: m.Files[i].Name, Path: path})
	}
	// Tell the sender, who is waiting to hear it and has no other way to
	// know: what it sent may not have arrived, and what was already here
	// from an earlier attempt it never sent at all.
	s.sc.Done()
	s.forget()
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

	s, err := open(ctx, o, em)
	if err != nil {
		return err
	}
	defer s.close()
	if s.manifest.Mode != wire.ModeReceive {
		return errIsOffer
	}
	em.emit(Event{Event: EvManifest, Mode: string(s.manifest.Mode)})

	var before uint64
	throttle := newThrottle(progressInterval)
	s.sc.SetProgress(func(file string, done, fileTotal uint64) {
		if throttle.allow(file, done == fileTotal) {
			em.emit(Event{Event: EvProgress, File: file, Done: done, Total: fileTotal,
				OverallDone: before + done, OverallTotal: total})
		}
	})
	for _, u := range uploads {
		if err := s.sc.Upload(ctx, u.path, u.name); err != nil {
			return err
		}
		before += u.size
		em.emit(Event{Event: EvUploaded, File: u.name})
	}
	s.sc.Done()
	s.forget()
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
