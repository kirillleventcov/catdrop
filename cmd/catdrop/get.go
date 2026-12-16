package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/kirillleventcov/catdrop/internal/engine"
)

const getUsage = `catdrop get opens an invitation and downloads what it offers. An interrupted
download keeps what arrived; run the same command again to resume it.

Usage:
  catdrop get [flags] <invitation> [folder]

An invitation is a link, including everything after its '#', or a catdrop1_
string. Quote it. Give '-' to read it from the CATDROP_INVITATION environment
variable instead, which keeps it off the command line. The folder defaults to the saved download-dir, or the
current directory.`

const putUsage = `catdrop put uploads files and folders into someone's inbox.

Usage:
  catdrop put [flags] <invitation> <file or folder>...`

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
			r.clear()
			return dir, confirm(ctx, "Download into "+dir+"?")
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

// confirm asks a yes/no question, and answers no if ctx ends first: a read
// from the terminal cannot be interrupted, so it would otherwise swallow
// Ctrl-C until Enter was pressed.
func confirm(ctx context.Context, prompt string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", prompt)
	answers := make(chan string, 1)
	go func() {
		var answer string
		fmt.Scanln(&answer)
		answers <- answer
	}()
	select {
	case answer := <-answers:
		answer = strings.ToLower(strings.TrimSpace(answer))
		return answer == "y" || answer == "yes"
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr)
		return false
	}
}
