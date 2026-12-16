package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/kirillleventcov/catdrop/internal/config"
	"github.com/kirillleventcov/catdrop/internal/engine"
)

// parseInterleaved parses args with fs and returns the arguments that are not
// flags, letting the two be mixed: 'catdrop send report.pdf --private' works
// as well as 'catdrop send --private report.pdf'. The flag package on its own
// stops at the first argument that is not a flag.
//
// Everything after a bare "--" is taken as an argument, which is how to name
// a file that begins with a dash.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				if help := helpFor[fs]; help != nil {
					help()
				}
				return nil, err
			}
			return nil, usageErr(fs.Name(), "%v", err)
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(positional, rest...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// newFlagSet returns a flag set for one subcommand that prints usage through
// the given text rather than the flag package's own.
func newFlagSet(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // errors are returned and printed once, by main
	// The flag package prints the usage on every mistake. Forty lines of
	// flags bury the one that says what the mistake was, so the usage is
	// kept for when it is asked for.
	fs.Usage = func() {}
	helpFor[fs] = func() {
		fmt.Fprintf(os.Stderr, "%s\n\nFlags:\n", synopsis)
		fs.SetOutput(os.Stderr)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
	}
	return fs
}

// helpFor holds each flag set's full description, shown for --help.
var helpFor = map[*flag.FlagSet]func(){}

// errHelp marks a request for help, which is not a failure.
var errHelp = flag.ErrHelp

// common is the flags every transfer command takes.
type common struct {
	configPath string
	jsonMode   bool
	verbose    bool

	relay     string
	region    string
	broker    string
	node      string
	private   optBool
	relayOnly bool
	hops      string
	via       string
	ca        string
}

// optBool is a boolean flag that remembers whether it was given, so that
// --private=false can override a saved 'private: true'.
type optBool struct{ set, value bool }

func (o *optBool) String() string   { return fmt.Sprint(o.value) }
func (o *optBool) IsBoolFlag() bool { return true }
func (o *optBool) Set(s string) error {
	switch strings.ToLower(s) {
	case "true", "1", "yes", "on":
		o.value = true
	case "false", "0", "no", "off":
		o.value = false
	default:
		return fmt.Errorf("%q is not true or false", s)
	}
	o.set = true
	return nil
}

// register adds the common flags to fs. sender says the command offers or
// accepts files, and so chooses the relay; a recipient learns the relay from
// the invitation.
func (c *common) register(fs *flag.FlagSet, sender bool) {
	fs.StringVar(&c.configPath, "config", "", "settings file to use instead of the default (see 'catdrop config path')")
	fs.BoolVar(&c.jsonMode, "json", false, "write events to stdout as JSON, one per line, instead of text; this is what the desktop app reads")
	fs.BoolVar(&c.verbose, "verbose", false, "enable the tunnel's own logging; this writes peer public keys and IP addresses")

	other := "sender"
	if sender {
		other = "recipient"
		fs.StringVar(&c.relay, "relay", "", "hostname of a relay to use instead of a public node, e.g. derp.example.com")
		fs.StringVar(&c.region, "relay-region", "", "instead of --relay: a DERP region as JSON, or @path to a file holding one; a local test node writes such a file")
		fs.StringVar(&c.broker, "broker", "", "base URL to store a short link at, e.g. https://catdrop.example; 'none' prints the whole invitation instead")
		fs.StringVar(&c.node, "node", "", "name of the public node to use as relay and broker, instead of the nearest")
	}
	fs.Var(&c.private, "private", "send everything through the relay, so the "+other+" is never told this machine's addresses, "+
		"and reach the relay through two hops run by different people when the registries offer them, so the relay is not told either; slower")
	fs.BoolVar(&c.relayOnly, "relay-only", false, "the first half of --private alone: the "+other+" is not told this machine's addresses, and the relay still sees them")
	fs.StringVar(&c.hops, "hops", "", "reach the relay and the broker through these hops in order, e.g. hop1.example,hop2.example (port 443 unless given), instead of hops chosen for you; implies --relay-only")
	fs.StringVar(&c.via, "via", "", "reach the relay and the broker through this SOCKS5 proxy, e.g. socks5://127.0.0.1:9050 for Tor; implies --relay-only")
	fs.StringVar(&c.ca, "ca", "", "PEM file of certificate authorities to trust for relays, hops and brokers besides the system's, for nodes of your own; a local test node writes one")
}

// load reads the saved settings these flags apply on top of.
func (c *common) load() (*config.Config, string, error) {
	if c.verbose {
		log.SetOutput(os.Stderr)
	}
	path := c.configPath
	if path == "" {
		var err error
		if path, err = config.DefaultPath(); err != nil {
			return nil, "", err
		}
	}
	cfg, err := config.Load(path)
	return cfg, path, err
}

// defaultRegistries is the registries a build uses when none are saved, comma
// separated. It is empty unless whoever built the binary set it, with
// -ldflags "-X main.defaultRegistries=https://...#regkey:...": a distribution
// that runs a network can ship a catdrop that works with nothing configured.
var defaultRegistries string

// network merges the flags over the saved settings. A flag that was given
// wins; a setting fills in what was not.
func (c *common) network(cfg *config.Config) (engine.Network, error) {
	n := engine.Network{
		Relay:       cfg.Relay,
		RelayRegion: cfg.RelayRegion,
		Broker:      cfg.Broker,
		Registries:  cfg.Registries,
		Node:        cfg.Node,
		Private:     cfg.Private,
		RelayOnly:   c.relayOnly,
		Hops:        cfg.Hops,
		Via:         cfg.Via,
		CA:          cfg.CA,
	}
	n.Registries = registriesOf(cfg)
	if c.relay != "" && c.region != "" {
		return n, errors.New("--relay and --relay-region are alternatives; give one")
	}
	if c.relay != "" {
		n.Relay, n.RelayRegion = splitList(c.relay), ""
	}
	if c.region != "" {
		n.Relay, n.RelayRegion = nil, c.region
	}
	if n.RelayRegion != "" && !strings.HasPrefix(n.RelayRegion, "@") && !strings.HasPrefix(strings.TrimSpace(n.RelayRegion), "{") {
		// The saved setting is a path; the engine takes JSON or @path.
		n.RelayRegion = "@" + n.RelayRegion
	}
	if c.broker != "" {
		n.Broker = c.broker
	}
	if c.node != "" {
		if c.relay != "" || c.region != "" {
			return n, errors.New("--node chooses a public node and --relay names a relay of your own; give one")
		}
		// A flag wins over a saved setting, and a saved relay would
		// otherwise be used without the node ever being looked up.
		n.Node, n.Relay, n.RelayRegion = c.node, nil, ""
	}
	if c.private.set {
		n.Private = c.private.value
	}
	if c.hops != "" {
		n.Hops = splitList(c.hops)
	}
	if c.via != "" {
		n.Via = c.via
	}
	if c.ca != "" {
		n.CA = c.ca
	}
	if !n.Private && !n.RelayOnly && c.hops == "" && c.via == "" {
		// Saved hops and a saved proxy are for private transfers only. Left
		// in place they would force every transfer through them.
		n.Hops, n.Via = nil, ""
	}
	return n, nil
}

// registriesOf returns the registries in force: the saved ones, or the ones
// this build came with when none are saved.
func registriesOf(cfg *config.Config) []string {
	if len(cfg.Registries) > 0 {
		return cfg.Registries
	}
	return splitList(defaultRegistries)
}

func splitList(s string) []string {
	var out []string
	for _, e := range strings.Split(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}
