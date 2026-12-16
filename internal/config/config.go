// Package config is catdrop's saved settings: the handful of things a person
// would otherwise have to pass on every command line.
//
// It holds where to rendezvous (a relay of the user's own, or registries of
// public nodes to choose one from), where short links are stored, and the
// privacy defaults. It holds no secrets of a session: tokens, session secrets
// and invitations never touch it. The one sensitive value it can carry is a
// proxy URL with credentials, which is why the file is written 0600.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Config is the saved settings. The zero value is a valid, empty configuration.
type Config struct {
	// Relay is the hostnames of the user's own DERP relay, alternates within
	// one region. Set, it takes precedence over anything a registry offers.
	Relay []string `json:"relay,omitempty"`

	// RelayRegion is a path to a DERP region as JSON, the alternative to
	// Relay for a relay that needs more than a hostname (a local test node
	// pins its self-signed certificate this way).
	RelayRegion string `json:"relay_region,omitempty"`

	// Broker is the base URL short links are stored at.
	Broker string `json:"broker,omitempty"`

	// Registries are references to signed lists of public nodes, each a URL
	// with the trusted key in its fragment. See internal/registry.
	Registries []string `json:"registries,omitempty"`

	// Node names the public node to prefer as relay and broker. Empty means
	// choose one.
	Node string `json:"node,omitempty"`

	// Private makes every transfer relay-only, and routed through hops when
	// hops are available, without having to ask each time.
	Private bool `json:"private,omitempty"`

	// Hops is a fixed hop chain for private transfers, in order. Empty means
	// choose hops from the registries.
	Hops []string `json:"hops,omitempty"`

	// Via is a SOCKS5 proxy URL for private transfers.
	Via string `json:"via,omitempty"`

	// DownloadDir is where received files go when no directory is given.
	DownloadDir string `json:"download_dir,omitempty"`

	// CA is a path to a PEM file of certificate authorities to trust for
	// hops and the broker in place of the system's, for nodes of your own
	// that have no public certificate.
	CA string `json:"ca,omitempty"`
}

// Dir returns the directory catdrop keeps its settings and identity in.
func Dir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("config: %w", err)
	}
	return filepath.Join(dir, "catdrop"), nil
}

// DefaultPath returns where the configuration file lives.
func DefaultPath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// Load reads the configuration at path. A file that does not exist is an
// empty configuration, not an error: nothing has been saved yet.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return &c, nil
}

// Save writes the configuration to path.
//
// It writes a temporary file and renames it into place, so a crash leaves the
// old settings or the new ones, never half of each.
func (c *Config) Save(path string) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	f, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op once the rename succeeds
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("config: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return fmt.Errorf("config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}

// A setting is one named value that 'catdrop config' can show and change.
type setting struct {
	help string
	get  func(*Config) string
	set  func(*Config, string) error
}

// settings maps each name 'catdrop config' understands to its field.
var settings = map[string]setting{
	"relay": {
		help: "hostname of your own DERP relay; several, comma-separated, are alternates in one region",
		get:  func(c *Config) string { return strings.Join(c.Relay, ",") },
		set:  func(c *Config, v string) error { c.Relay = splitList(v); return nil },
	},
	"relay-region": {
		help: "path to a DERP region as JSON, instead of relay",
		get:  func(c *Config) string { return c.RelayRegion },
		set:  func(c *Config, v string) error { c.RelayRegion = v; return nil },
	},
	"broker": {
		help: "base URL short links are stored at, e.g. https://catdrop.example",
		get:  func(c *Config) string { return c.Broker },
		set:  func(c *Config, v string) error { c.Broker = v; return nil },
	},
	"registries": {
		help: "signed lists of public nodes, comma-separated, each a URL with its key after '#'",
		get:  func(c *Config) string { return strings.Join(c.Registries, ",") },
		set:  func(c *Config, v string) error { c.Registries = splitList(v); return nil },
	},
	"node": {
		help: "name of the public node to prefer as relay and broker",
		get:  func(c *Config) string { return c.Node },
		set:  func(c *Config, v string) error { c.Node = v; return nil },
	},
	"private": {
		help: "true to make every transfer relay-only and routed through hops",
		get:  func(c *Config) string { return strconv.FormatBool(c.Private) },
		set: func(c *Config, v string) error {
			if v == "" {
				c.Private = false
				return nil
			}
			switch strings.ToLower(v) {
			case "true", "1", "yes", "on":
				c.Private = true
			case "false", "0", "no", "off":
				c.Private = false
			default:
				return fmt.Errorf("config: private is true or false, not %q", v)
			}
			return nil
		},
	},
	"hops": {
		help: "fixed hop chain for private transfers, comma-separated, in order",
		get:  func(c *Config) string { return strings.Join(c.Hops, ",") },
		set:  func(c *Config, v string) error { c.Hops = splitList(v); return nil },
	},
	"via": {
		help: "SOCKS5 proxy for private transfers, e.g. socks5://127.0.0.1:9050",
		get:  func(c *Config) string { return c.Via },
		set:  func(c *Config, v string) error { c.Via = v; return nil },
	},
	"ca": {
		help: "PEM file of certificates to trust besides the system's, for relays, hops and brokers of your own",
		get:  func(c *Config) string { return c.CA },
		set:  func(c *Config, v string) error { c.CA = v; return nil },
	},
	"download-dir": {
		help: "directory received files go to when none is given",
		get:  func(c *Config) string { return c.DownloadDir },
		set:  func(c *Config, v string) error { c.DownloadDir = v; return nil },
	},
}

// Keys returns every setting name, sorted.
func Keys() []string {
	out := make([]string, 0, len(settings))
	for k := range settings {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Help returns the one-line description of a setting.
func Help(key string) string { return settings[key].help }

// Get returns a setting's value as text. An unset setting is "", except
// private, which is "false".
func (c *Config) Get(key string) (string, error) {
	s, ok := settings[key]
	if !ok {
		return "", unknownKey(key)
	}
	return s.get(c), nil
}

// Set changes a setting from text. An empty value clears it.
func (c *Config) Set(key, value string) error {
	s, ok := settings[key]
	if !ok {
		return unknownKey(key)
	}
	return s.set(c, strings.TrimSpace(value))
}

func unknownKey(key string) error {
	return fmt.Errorf("config: no setting named %q; the settings are %s", key, strings.Join(Keys(), ", "))
}

func splitList(v string) []string {
	var out []string
	for _, e := range strings.Split(v, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}
