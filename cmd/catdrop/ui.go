package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kirillleventcov/catdrop/internal/config"
	"github.com/kirillleventcov/catdrop/internal/desktop"
	"github.com/kirillleventcov/catdrop/internal/ui"
)

const uiUsage = `catdrop ui opens catdrop in your browser: sending, receiving, your inbox and
the settings, all in one window. It serves the page from this machine only,
and runs until Ctrl-C, or until the page has been closed for a while with
nothing being sent or received.

Usage:
  catdrop ui [flags]`

func cmdUI(args []string) error {
	fs := newFlagSet("ui", uiUsage)
	configPath := fs.String("config", "", "settings file to use and edit instead of the default (see 'catdrop config path')")
	noOpen := fs.Bool("no-open", false, "print the address to open instead of opening the browser")
	noDialogs := fs.Bool("no-dialogs", false, "type file and folder paths instead of choosing them in the system's dialogs")
	idle := fs.Duration("idle-exit", 2*time.Minute, "quit after the page has been closed this long with nothing being sent or received; 0 never does")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("usage: catdrop ui [flags]")
	}

	path := *configPath
	if path == "" {
		if path, err = config.DefaultPath(); err != nil {
			return err
		}
	}
	// Every transfer runs with this path, and the settings page edits it.
	if path, err = filepath.Abs(path); err != nil {
		return err
	}
	// Read the settings once now, so that a broken file is reported here
	// rather than as a failure of every transfer.
	if _, err := config.Load(path); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot find this program to run transfers with: %w", err)
	}

	srv, err := ui.New(ui.Options{
		ConfigPath: path,
		Command:    ui.ExecCommand(exe),
		NoDialogs:  *noDialogs,
		IdleExit:   *idle,

		DefaultRegistries: splitList(defaultRegistries),
	})
	if err != nil {
		return err
	}
	ctx, stop := interruptible()
	defer stop()

	url := srv.URL()
	if *noOpen {
		fmt.Println(url)
		fmt.Fprintln(os.Stderr, "catdrop: open that address in your browser; it works on this machine only. Ctrl-C quits")
	} else {
		octx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := desktop.OpenURL(octx, url)
		cancel()
		if err != nil {
			fmt.Println(url)
			fmt.Fprintln(os.Stderr, "catdrop: could not open the browser; open that address in it. Ctrl-C quits")
		} else {
			fmt.Fprintf(os.Stderr, "catdrop: opened in your browser. If it did not appear, open:\n%s\nCtrl-C quits\n", url)
		}
	}
	err = srv.Run(ctx)
	switch {
	case ctx.Err() != nil:
		fmt.Fprintln(os.Stderr, "catdrop: stopped every transfer; the invitations no longer work")
	case err == nil:
		fmt.Fprintln(os.Stderr, "catdrop: quit, since the page was closed and nothing was being sent or received")
	}
	return err
}
