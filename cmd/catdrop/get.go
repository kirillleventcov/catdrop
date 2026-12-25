package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/human"
)

const getUsage = `catdrop get opens an invitation and downloads what it offers. An interrupted
download keeps what arrived; run the same command again to resume it.

Usage:
  catdrop get [flags] <invitation> [folder]

An invitation is a link, including everything after its '#', or a catdrop1_
string. Quote it. Give '-' to read it from the CATDROP_INVITATION environment
variable instead, which keeps it off the command line.

The folder defaults to the saved download-dir, or the current directory.

Examples:
  catdrop get 'https://node.example/i/...#...'            shows what it is, and asks
  catdrop get --yes 'https://node.example/i/...#...' ~/in  into a folder, without asking`

const putUsage = `catdrop put uploads files and folders into someone's inbox.

Usage:
  catdrop put [flags] <invitation> <file or folder>...

Examples:
  catdrop put 'https://node.example/i/...#...' report.pdf photos/`

// openFlags is the flags 'get' and 'put' share.
type openFlags struct {
	common
	identity  string
	ephemeral bool
	control   bool
}

func (g *openFlags) register(fs *flag.FlagSet) {
	g.common.register(fs, false)
	fs.StringVar(&g.identity, "identity", engine.DefaultIdentityPath(), "path to this client's persistent identity; created on first use")
	fs.BoolVar(&g.ephemeral, "ephemeral", false, "use a throwaway identity and keep no copy of a fetched invitation; an interrupted transfer then cannot be resumed")
	fs.BoolVar(&g.control, "control", false, "for programs driving catdrop: read instructions from stdin, and stop when it closes")
}

// invitationEnv names the environment variable an invitation is read from
// when '-' is given in its place. A program that starts catdrop uses it: an
// invitation is a secret, and a command line can be read by every user of the
// machine, where the environment of a process is its owner's alone.
const invitationEnv = "CATDROP_INVITATION"

func (g *openFlags) options(invitation string) (engine.OpenOptions, string, error) {
	if invitation == "-" {
		if invitation = os.Getenv(invitationEnv); invitation == "" {
			return engine.OpenOptions{}, "", errors.New("'-' reads the invitation from the " + invitationEnv + " environment variable, which is not set")
		}
	}
	o := engine.OpenOptions{
		Invitation:   strings.TrimSpace(invitation),
		IdentityFile: g.identity,
		Ephemeral:    g.ephemeral,
		Verbose:      g.verbose,
	}
	cfg, _, err := g.load()
	if err != nil {
		return o, "", err
	}
	o.Network, err = g.network(cfg)
	return o, cfg.DownloadDir, err
}

func cmdGet(args []string) error {
	var g openFlags
	fs := newFlagSet("get", getUsage)
	g.register(fs)
	out := fs.String("out", "", "folder to download into; the same as naming it after the invitation")
	yes := fs.Bool("yes", false, "do not ask before downloading")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return usageErr("get", "give the invitation, and optionally a folder to save into: catdrop get '<invitation>' [folder]")
	}
	o, saved, err := g.options(pos[0])
	if err != nil {
		return err
	}
	dir := "."
	if saved != "" {
		dir = saved
	}
	if *out != "" {
		dir = *out
	}
	if len(pos) == 2 {
		dir = pos[1]
	}
	if g.jsonMode && !*yes && !g.control {
		return errors.New("with --json there is nobody to ask: pass --yes to download without asking, " +
			"or --control to be told over stdin")
	}

	r := newRenderer(g.jsonMode)
	o.Emit = r.emit
	ctx, stop := interruptible()
	defer stop()
	var ctl *control
	if g.control {
		ctl = startControl(stop)
	}

	decide := func(ctx context.Context, offer []engine.FileInfo, total uint64) (string, bool) {
		switch {
		case *yes:
			return dir, true
		case ctl != nil:
			// The program driving this has the offer, from the manifest
			// event, and answers when its user has.
			for {
				m, ok := ctl.next(ctx)
				if !ok || m.Cmd == "cancel" {
					return "", false
				}
				if m.Cmd == "accept" {
					if m.Dir != "" {
						return m.Dir, true
					}
					return dir, true
				}
			}
		default:
			return dir, r.approve(ctx, offer, total, dir)
		}
	}
	err = engine.Receive(ctx, o, decide)
	return reported(err, g.jsonMode, ctx)
}

func cmdPut(args []string) error {
	var g openFlags
	fs := newFlagSet("put", putUsage)
	g.register(fs)
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return usageErr("put", "give the invitation and what to upload: catdrop put '<invitation>' <file or folder>...")
	}
	o, _, err := g.options(pos[0])
	if err != nil {
		return err
	}
	r := newRenderer(g.jsonMode)
	o.Emit = r.emit
	ctx, stop := interruptible()
	defer stop()
	if g.control {
		startControl(stop)
	}
	err = engine.Put(ctx, o, pos[1:])
	return reported(err, g.jsonMode, ctx)
}

// approve asks whether to download what is on offer. The answer is no unless
// it is yes: also when there is nobody to give one.
func (r *renderer) approve(ctx context.Context, offer []engine.FileInfo, total uint64, dir string) bool {
	r.clear()
	question := fmt.Sprintf("Save %s, %s, to %s?", human.Count(len(offer), "file"), human.Bytes(total), tidyPath(dir))
	choices := "[y/N]"
	if r.tty && len(offer) > listed {
		choices = "[y/N, or l to list them all]"
	}
	for {
		fmt.Fprintf(r.w, "%s %s ", r.paint(bold, question), choices)
		answer, err := readAnswer(ctx)
		switch {
		case ctx.Err() != nil:
			fmt.Fprintln(r.w)
			return false
		case answer == "" && err != nil:
			// The end of input, not somebody pressing Enter.
			fmt.Fprintln(r.w)
			r.screen.say(markWarn, "there is nobody here to ask; to download without asking, pass --yes")
			return false
		case (answer == "l" || answer == "list") && len(offer) > listed:
			r.listing(offer, true)
		default:
			return answer == "y" || answer == "yes"
		}
	}
}

// readAnswer reads a line from the terminal, or gives up when ctx ends: a
// read from the terminal cannot be interrupted, so it would otherwise swallow
// Ctrl-C until Enter was pressed.
func readAnswer(ctx context.Context) (string, error) {
	type line struct {
		text string
		err  error
	}
	ch := make(chan line, 1)
	go func() {
		// One byte at a time, so that nothing after this line is taken.
		var b []byte
		var c [1]byte
		for {
			n, err := os.Stdin.Read(c[:])
			if n == 1 && c[0] == '\n' {
				ch <- line{string(b), nil}
				return
			}
			if n == 1 {
				b = append(b, c[0])
			}
			if err != nil {
				ch <- line{string(b), err}
				return
			}
		}
	}()
	select {
	case l := <-ch:
		return strings.ToLower(strings.TrimSpace(l.text)), l.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
