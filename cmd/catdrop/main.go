// Command catdrop sends a file to someone, and receives one.
//
// It is the whole client: 'catdrop send' offers files and prints an
// invitation, 'catdrop get' opens one, 'catdrop inbox' and 'catdrop put' are
// the same the other way round, and 'catdrop ui' is all of it in a window.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/kirillleventcov/catdrop/internal/engine"
)

// version is set at build time; see the Makefile.
var version = "dev"

const usageText = `catdrop sends files straight to another person, encrypted end to end, with no
copy stored anywhere in between.

Usage:
  catdrop send <file or folder>...     offer files; prints an invitation to hand over
  catdrop get <invitation> [folder]    download what an invitation offers
  catdrop inbox [folder]               accept files instead; prints an invitation
  catdrop put <invitation> <file>...   upload into someone's inbox
  catdrop ui                           do all of the above in a window

  catdrop nodes                        the public nodes in use, and the registries listing them
  catdrop config                       saved settings
  catdrop key                          this machine's public key, for a sender's --allow
  catdrop registry                     for registry maintainers: make a key, sign a list
  catdrop version

'catdrop <command> --help' describes a command and its flags.`

func main() {
	// The tunnel library writes to the standard logger now and then, with
	// addresses in what it writes. --verbose turns that back on.
	log.SetOutput(io.Discard)
	err := run(os.Args[1:])
	switch {
	case err == nil:
	case errors.Is(err, errHelp):
	case errors.Is(err, errReported):
		os.Exit(1)
	default:
		msg := engine.Message(err)
		if wantsJSON(os.Args[1:]) {
			// A program reading events is owed an end to them, whatever
			// stopped the command before there was anything to report.
			// On one line: a usage error is laid out for a terminal.
			b, _ := json.Marshal(engine.Event{Event: engine.EvEnd, Reason: engine.ReasonError,
				Message: strings.Join(strings.Fields(msg), " "), Code: engine.CodeOf(err)})
			fmt.Println(string(b))
		}
		fmt.Fprintf(os.Stderr, "catdrop: %s\n", msg)
		os.Exit(1)
	}
}

// wantsJSON reports whether --json was given, as far as that can be told
// without the flags having parsed: this runs when they may not have.
func wantsJSON(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "--json", "-json", "--json=true", "-json=true":
			return true
		}
	}
	return false
}

// errReported is returned when whatever went wrong has already been shown,
// so that main exits non-zero without saying it twice.
var errReported = errors.New("already reported")

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usageText)
		return errReported
	}
	cmd, args := args[0], args[1:]
	switch cmd {
	case "send":
		return cmdSend(args)
	case "inbox":
		return cmdInbox(args)
	case "get", "receive", "open":
		return cmdGet(args)
	case "put":
		return cmdPut(args)
	case "ui":
		return cmdUI(args)
	case "nodes":
		return cmdNodes(args)
	case "config":
		return cmdConfig(args)
	case "key":
		return cmdKey(args)
	case "registry":
		return cmdRegistry(args)
	case "version", "--version":
		fmt.Println("catdrop", version)
		return nil
	case "help", "--help", "-h":
		fmt.Println(usageText)
		return nil
	default:
		return fmt.Errorf("unknown command %q; 'catdrop help' lists them", cmd)
	}
}

// usageErr is an error for a command given wrongly. It says what was wrong
// and where the full description is, and leaves the description itself out:
// forty lines of flags bury the one line that matters.
func usageErr(cmd, format string, args ...any) error {
	return fmt.Errorf(format+"\n         'catdrop %s --help' has the details", append(args, cmd)...)
}

// interruptible returns a context that Ctrl-C or SIGTERM cancels, so a
// transfer can stop cleanly: a sender drains, a download keeps what it has.
//
// The first signal is all it catches. Once it has fired, the default
// behaviour is restored, so a second Ctrl-C ends the process at once should
// anything still be stuck.
func interruptible() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, func() { stop() })
	return ctx, stop
}

// controlMsg is one instruction from a program driving catdrop over stdin.
type controlMsg struct {
	// Cmd is "stop", "accept" or "cancel".
	Cmd string `json:"cmd"`
	// Dir is where to download to, with "accept".
	Dir string `json:"dir,omitempty"`
}

// control reads instructions from stdin, one JSON object per line, for a
// program that drives catdrop (--control). "stop", and the end of input, end
// the transfer the way Ctrl-C does: the end of input is how a parent that
// has died, or simply closed the pipe, stops its child on every platform,
// including the ones where a signal cannot be sent to it.
type control struct {
	msgs chan controlMsg
}

func startControl(stop context.CancelFunc) *control {
	c := &control{msgs: make(chan controlMsg, 4)}
	go func() {
		defer stop()
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			var m controlMsg
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				continue
			}
			if m.Cmd == "stop" {
				return
			}
			select {
			case c.msgs <- m:
			default: // nobody is waiting for an answer; drop it
			}
		}
	}()
	return c
}

// next waits for the next instruction, or for ctx to end.
func (c *control) next(ctx context.Context) (controlMsg, bool) {
	select {
	case m := <-c.msgs:
		return m, true
	case <-ctx.Done():
		return controlMsg{}, false
	}
}
