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
		fmt.Fprintf(os.Stderr, "catdrop: settings in %s\n\n", path)
		for _, k := range config.Keys() {
			v, _ := cfg.Get(k)
			if v == "" {
				v = "(not set)"
			}
			fmt.Printf("%-13s %s\n", k, v)
			fmt.Fprintf(os.Stderr, "%-13s   %s\n", "", config.Help(k))
		}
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
			v = "(not set)"
		}
		fmt.Fprintf(os.Stderr, "catdrop: %s is now %s\n", args[1], v)
		return nil

	default:
		return usageErr("config", "unknown config command %q", args[0])
	}
}
