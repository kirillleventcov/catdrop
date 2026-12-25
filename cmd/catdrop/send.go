package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/kirillleventcov/catdrop/internal/desktop"
	"github.com/kirillleventcov/catdrop/internal/engine"
)

const sendUsage = `catdrop send offers files and folders, and prints an invitation to hand to
whoever should have them. It runs until they have them, and the invitation
stops working the moment it exits.

Usage:
  catdrop send [flags] <file or folder>...

Examples:
  catdrop send report.pdf                    for one person
  catdrop send --to=3 photos/                for the first three people to open it
  catdrop send --anyone --expire=6h talk.mp4 for anyone who gets the link, for six hours
  catdrop send --private report.pdf          without telling the recipient your IP address
  catdrop send --qr report.pdf               with a code to open on a phone`

const inboxUsage = `catdrop inbox accepts files instead of offering them: it prints an invitation,
and whoever holds it can put files into the folder, and nothing else.

Usage:
  catdrop inbox [flags] [folder]

The folder defaults to the saved download-dir, or the current directory.`

// shareFlags is the flags 'send' and 'inbox' share.
type shareFlags struct {
	common
	expire   time.Duration
	keep     bool
	hint     string
	port     uint
	identity string
	iUnder   bool
	ttl      time.Duration
	copy     bool
	qr       bool
	control  bool
}

func (s *shareFlags) register(fs *flag.FlagSet) {
	s.common.register(fs, true)
	fs.DurationVar(&s.expire, "expire", engine.DefaultExpire, "stop after this long whether or not a transfer happened; the invitation dies with the command")
	fs.BoolVar(&s.keep, "keep", false, "keep serving after the transfer completes, until --expire or Ctrl-C")
	fs.StringVar(&s.hint, "hint", "", "short description shown to the recipient before they connect; visible to anyone holding the whole invitation")
	fs.UintVar(&s.port, "port", engine.DefaultPort, "TCP port to serve inside the tunnel")
	fs.StringVar(&s.identity, "identity", "", "path to a saved tailcat keyfile to reuse; the address it produces is STABLE across runs (see --i-understand-saved-keys)")
	fs.BoolVar(&s.iUnder, "i-understand-saved-keys", false, "required with --identity: acknowledge that a saved key makes the address reusable across runs")
	fs.DurationVar(&s.ttl, "ttl", 0, "how long a short link stays at the broker; by default, as long as --expire")
	fs.BoolVar(&s.copy, "copy", false, "also copy the invitation to the clipboard")
	fs.BoolVar(&s.qr, "qr", false, "also draw the link as a QR code, to open it on a phone")
	fs.BoolVar(&s.control, "control", false, "for programs driving catdrop: read instructions from stdin, and stop when it closes")
}

// options turns the flags into engine options, apart from what is on offer.
func (s *shareFlags) options() (engine.ShareOptions, error) {
	var o engine.ShareOptions
	cfg, _, err := s.load()
	if err != nil {
		return o, err
	}
	if o.Network, err = s.network(cfg); err != nil {
		return o, err
	}
	if s.port == 0 || s.port > 65535 {
		return o, fmt.Errorf("--port %d is out of range", s.port)
	}
	if s.identity != "" {
		if !s.iUnder {
			return o, errors.New("--identity requires --i-understand-saved-keys: a saved key gives " +
				"every run the same address, so an invitation from a previous run still reaches this one")
		}
		if s.relay != "" || s.region != "" {
			return o, errors.New("--identity already names a relay; drop --relay")
		}
		// The saved key names its own relay, whatever the settings say.
		o.Network.Relay, o.Network.RelayRegion = nil, ""
	}
	o.Expire = s.expire
	o.Keep = s.keep
	o.Hint = s.hint
	o.Port = uint16(s.port)
	o.SavedIdentity = s.identity
	o.LinkTTL = s.ttl
	o.Verbose = s.verbose
	return o, nil
}

// run serves until done, showing events as they come.
func (s *shareFlags) run(o engine.ShareOptions) error {
	r := newRenderer(s.jsonMode)
	r.qr = s.qr
	o.Emit = func(ev engine.Event) {
		r.emit(ev)
		if ev.Event == engine.EvInvitation && s.copy {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := desktop.Copy(cctx, ev.Invitation); err != nil {
				r.emit(engine.Event{Event: engine.EvLog, Level: "warn", Message: "could not copy the invitation to the clipboard: " + err.Error()})
			} else {
				r.emit(engine.Event{Event: engine.EvLog, Level: "info", Message: "the invitation is on the clipboard"})
			}
		}
	}
	ctx, stop := interruptible()
	defer stop()
	if s.control {
		startControl(stop)
	}
	err := engine.Share(ctx, o)
	return reported(err, s.jsonMode, ctx)
}

// reported decides whether main still has anything to say about err. With
// --json the final event already carries it, and an interruption was the
// user's own doing and has been acknowledged.
func reported(err error, jsonMode bool, ctx context.Context) error {
	switch {
	case err == nil:
		return nil
	case jsonMode, ctx.Err() != nil, engine.IsDeclined(err), errors.Is(err, engine.ErrUnclaimed):
		return errReported
	default:
		return err
	}
}

func cmdSend(args []string) error {
	var s shareFlags
	fs := newFlagSet("send", sendUsage)
	s.register(fs)
	to := fs.Int("to", 1, "how many people the invitation is for: the first that many to open it are the only ones it will ever serve")
	anyone := fs.Bool("anyone", false, "serve whoever holds the invitation, with no limit; it is then as public as wherever you post it")
	allow := fs.String("allow", "", "comma-separated public keys of the only recipients to admit, from the very first handshake (they print theirs with 'catdrop key')")
	pick := fs.Bool("pick", false, "choose the files in the system's file dialog instead of naming them")
	paths, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	o, err := s.options()
	if err != nil {
		return err
	}

	if *pick {
		ctx, stop := interruptible()
		chosen, err := desktop.ChooseFiles(ctx, "Choose files to send")
		stop()
		switch {
		case errors.Is(err, desktop.ErrCancelled):
			return errors.New("nothing chosen")
		case errors.Is(err, desktop.ErrUnavailable):
			return errors.New("this machine has no file dialog catdrop can use; name the files instead")
		case err != nil:
			return err
		}
		paths = append(paths, chosen...)
	}
	if len(paths) == 0 {
		return usageErr(fs.Name(), "say what to send: name files or folders, or pass --pick to choose them in a dialog")
	}
	if *to < 1 {
		return errors.New("--to must be at least 1; for no limit, pass --anyone")
	}

	o.Paths = paths
	o.Recipients = *to
	if *anyone {
		o.Recipients = 0
	}
	o.Allow = splitList(*allow)
	return s.run(o)
}

func cmdInbox(args []string) error {
	var s shareFlags
	fs := newFlagSet("inbox", inboxUsage)
	s.register(fs)
	to := fs.Int("to", 1, "how many people may put files in: the first that many to open the invitation are the only ones it will ever serve")
	anyone := fs.Bool("anyone", false, "let whoever holds the invitation put files in, with no limit, until --expire or Ctrl-C")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usageErr("inbox", "name one folder to receive into, or none for the usual one")
	}
	if *to < 1 {
		return errors.New("--to must be at least 1; for no limit, pass --anyone")
	}
	o, err := s.options()
	if err != nil {
		return err
	}
	cfg, _, err := s.load()
	if err != nil {
		return err
	}
	o.ReceiveDir = "."
	if cfg.DownloadDir != "" {
		o.ReceiveDir = cfg.DownloadDir
	}
	if len(pos) == 1 {
		o.ReceiveDir = pos[0]
	}
	o.Recipients = *to
	if *anyone {
		o.Recipients = 0
	}
	return s.run(o)
}

func cmdKey(args []string) error {
	fs := newFlagSet("key", "catdrop key prints this machine's public key. Give it to a sender so they can run:\n  catdrop send --allow=<key> ...")
	identity := fs.String("identity", engine.DefaultIdentityPath(), "path to this client's persistent identity; created on first use")
	if _, err := parseInterleaved(fs, args); err != nil {
		return err
	}
	id, created, err := engine.LoadOrCreateIdentity(*identity)
	if err != nil {
		return err
	}
	if created {
		note("created a new client identity at %s", *identity)
	}
	fmt.Println(id.PeerKey())
	note("give this to a sender so they can run: catdrop send --allow=<key> ...")
	return nil
}
