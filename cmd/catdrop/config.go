package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/kirillleventcov/catdrop/internal/config"
)

const configUsage = `catdrop config shows and changes the saved settings.

Usage:
  catdrop config                    show every setting
  catdrop config set <name> <value> save a setting
  catdrop config unset <name>       clear a setting
  catdrop config get <name>         print one setting
  catdrop config path               print where the settings file is`

func cmdConfig(args []string) error {
	var c common
	fs := newFlagSet("config", configUsage)
	fs.StringVar(&c.configPath, "config", "", "settings file to use instead of the default")
	args, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	cfg, path, err := c.load()
	if err != nil {
		return err
	}

	if len(args) == 0 {
		args = []string{"show"}
	}
	switch args[0] {
	case "show":
		showConfig(newScreen(os.Stdout), cfg, path)
		return nil

	case "path":
		fmt.Println(path)
		return nil

	case "get":
		if len(args) != 2 {
			return errors.New("usage: catdrop config get <name>")
		}
		v, err := cfg.Get(args[1])
		if err != nil {
			return err
		}
		fmt.Println(v)
		return nil

	case "set", "unset":
		var value string
		switch {
		case args[0] == "set" && len(args) == 3:
			value = args[2]
		case args[0] == "unset" && len(args) == 2:
		default:
			return errors.New("usage: catdrop config set <name> <value>, or catdrop config unset <name>")
		}
		if err := cfg.Set(args[1], value); err != nil {
			return err
		}
		if err := cfg.Save(path); err != nil {
			return err
		}
		v, _ := cfg.Get(args[1])
		if v == "" {
			v = notSet
		}
		done("%s is now %s", args[1], v)
		return nil

	default:
		return usageErr("config", "unknown config command %q", args[0])
	}
}

const notSet = "(not set)"

// showConfig lists every setting: with what each is for when a person is
// reading, and one to a line when something else is.
func showConfig(s screen, cfg *config.Config, path string) {
	wide := 0
	for _, k := range config.Keys() {
		wide = max(wide, len(k))
	}
	if s.tty {
		fmt.Fprintf(s.w, "%s\n\n", s.paint(dim, "Settings in "+tidyPath(path)))
	}
	for _, k := range config.Keys() {
		v, _ := cfg.Get(k)
		style := green
		if v == "" {
			v, style = notSet, dim
		}
		if !s.tty {
			fmt.Fprintf(s.w, "%s  %s\n", pad(k, wide), v)
			continue
		}
		fmt.Fprintf(s.w, "%s  %s\n", s.paint(bold, pad(k, wide)), s.paint(style, v))
		for _, line := range wrap(config.Help(k), min(s.width(), 90)-wide-3) {
			fmt.Fprintf(s.w, "%s  %s\n", pad("", wide), s.paint(dim, line))
		}
	}
	if s.tty {
		fmt.Fprintf(s.w, "\n%s\n", s.paint(dim, "Change one with: catdrop config set <name> <value>"))
	}
}
