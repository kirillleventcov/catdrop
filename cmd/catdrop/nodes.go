package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/registry"
)

const nodesUsage = `catdrop nodes shows the public nodes catdrop can use, and manages the
registries that list them.

A registry is a signed list of nodes at a URL. You trust one by its key, which
is the part of its address after '#'. Whoever holds that key decides which
nodes you are offered, so add registries from people you have reason to trust.

Usage:
  catdrop nodes                 list the nodes your registries offer
  catdrop nodes add <address>   trust a registry: https://.../nodes.json#regkey:...
  catdrop nodes remove <url>    stop using a registry
  catdrop nodes update          fetch every registry again now
  catdrop nodes ping            measure how quickly each node answers

These requests go through the 'via' setting's proxy, if there is one. Without
it, 'ping' shows this machine's IP address to every node on the lists.`

func cmdNodes(args []string) error {
	var c common
	fs := newFlagSet("nodes", nodesUsage)
	fs.StringVar(&c.configPath, "config", "", "settings file to use instead of the default")
	fs.BoolVar(&c.jsonMode, "json", false, "print the nodes as JSON")
	args, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	cfg, path, err := c.load()
	if err != nil {
		return err
	}
	warn := func(format string, a ...any) { fmt.Fprintf(os.Stderr, "catdrop: WARNING: "+format+"\n", a...) }
	ctx, stop := interruptible()
	defer stop()

	if len(args) == 0 {
		args = []string{"list"}
	}
	switch args[0] {
	case "list", "update", "ping":
		refs := registriesOf(cfg)
		if len(refs) == 0 {
			return errors.New("no registry is configured. Add one with: catdrop nodes add <address>")
		}
		n := engine.Network{Registries: refs, Via: cfg.Via, CA: cfg.CA}
		nodes, err := n.Nodes(ctx, args[0] == "update", warn)
		if err != nil {
			return err
		}
		var latency map[string]string
		if args[0] == "ping" {
			results, err := n.TimeNodes(ctx, nodes)
			if err != nil {
				return err
			}
			latency = map[string]string{}
			for _, res := range results {
				if res.Err != nil {
					latency[res.Name] = "no answer"
				} else {
					latency[res.Name] = fmt.Sprintf("%d ms", max(1, res.Latency.Round(time.Millisecond).Milliseconds()))
				}
			}
		}
		return printNodes(nodes, latency, c.jsonMode)

	case "add":
		if len(args) != 2 {
			return errors.New("usage: catdrop nodes add <address>")
		}
		ref, err := registry.ParseRef(args[1])
		if err != nil {
			return err
		}
		// Fetch and verify before saving, so a mistyped key is caught now
		// rather than as a warning on every later transfer.
		n := engine.Network{Registries: []string{ref.String()}, Via: cfg.Via, CA: cfg.CA}
		nodes, err := n.Nodes(ctx, true, warn)
		if err != nil {
			return err
		}
		// Adding to the registries this build came with keeps them: they
		// are written out with the new one, where they can be seen and
		// taken away.
		cfg.Registries = append([]string(nil), registriesOf(cfg)...)
		for i, have := range cfg.Registries {
			if old, err := registry.ParseRef(have); err == nil && old.URL == ref.URL {
				cfg.Registries = append(cfg.Registries[:i], cfg.Registries[i+1:]...)
				break
			}
		}
		cfg.Registries = append(cfg.Registries, ref.String())
		if err := cfg.Save(path); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "catdrop: added %s, which lists %s\n", ref.URL, count(len(nodes), "node"))
		return nil

	case "remove":
		if len(args) != 2 {
			return errors.New("usage: catdrop nodes remove <url>")
		}
		want := args[1]
		if ref, err := registry.ParseRef(want); err == nil {
			want = ref.URL
		}
		kept := cfg.Registries[:0]
		for _, have := range cfg.Registries {
			url := have
			if ref, err := registry.ParseRef(have); err == nil {
				url = ref.URL
			}
			if url != want && have != args[1] {
				kept = append(kept, have)
			}
		}
		if len(kept) == len(cfg.Registries) {
			return fmt.Errorf("no registry at %s is configured", want)
		}
		cfg.Registries = kept
		if err := cfg.Save(path); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "catdrop: removed %s\n", want)
		return nil

	default:
		return usageErr("nodes", "unknown nodes command %q", args[0])
	}
}

func printNodes(nodes []registry.Node, latency map[string]string, asJSON bool) error {
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(nodes)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	head := "NAME\tOPERATOR\tWHERE\tRELAY\tHOP\tSHORT LINKS"
	if latency != nil {
		head += "\tANSWERS IN"
	}
	fmt.Fprintln(w, head)
	for _, n := range nodes {
		yes := func(s string) string {
			if s == "" {
				return "no"
			}
			return "yes"
		}
		where := n.Country
		if where == "" {
			where = "-"
		}
		line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s", n.Name, n.Operator, where, n.RelayAddr(), yes(n.Hop), yes(n.Broker))
		if latency != nil {
			line += "\t" + latency[n.Name]
		}
		fmt.Fprintln(w, line)
	}
	return w.Flush()
}

const registryUsage = `catdrop registry is for whoever maintains a registry of public nodes: it makes
the key, and signs the list.

A registry is one signed file served from any HTTPS address. People trust it
by its public key, so the private key is the registry: keep it offline.

Usage:
  catdrop registry keygen [--out=registry.key]
        make a key pair; the private key goes to the file, the public key is printed

  catdrop registry sign --key=registry.key [--name=...] [--days=30] <nodes.json>
        sign a list of nodes and print the registry file. nodes.json is a JSON
        array of node entries, as 'catnode' prints them on start.

  catdrop registry resign --key=new.key <registry.json>
        add a signature to a registry file, to bring in a new key while the
        old one is still trusted

  catdrop registry verify <address>
        fetch a registry and check it, as a client would`

func cmdRegistry(args []string) error {
	fs := newFlagSet("registry", registryUsage)
	out := fs.String("out", "", "file to write to instead of the default")
	keyFile := fs.String("key", "", "file holding the registry's private key")
	name := fs.String("name", "catdrop nodes", "what the registry calls itself")
	days := fs.Int("days", 30, "how many days the signed list stays valid; clients refuse it after that, so sign again before then")
	args, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(args) == 0 {
		return usageErr("registry", "no registry command given")
	}

	readKey := func() (registry.PrivateKey, error) {
		if *keyFile == "" {
			return registry.PrivateKey{}, errors.New("--key is required: the file 'catdrop registry keygen' wrote")
		}
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return registry.PrivateKey{}, err
		}
		return registry.ParsePrivateKey(strings.TrimSpace(string(b)))
	}
	write := func(doc []byte) error {
		if *out == "" {
			_, err := os.Stdout.Write(append(doc, '\n'))
			return err
		}
		return os.WriteFile(*out, append(doc, '\n'), 0o644)
	}

	switch args[0] {
	case "keygen":
		path := *out
		if path == "" {
			path = "registry.key"
		}
		priv, err := registry.GenerateKey()
		if err != nil {
			return err
		}
		// O_EXCL: never replace a key that exists. Losing a registry's key
		// strands everyone who trusts it.
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(priv.Encode() + "\n"); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		fmt.Println(priv.Public())
		fmt.Fprintf(os.Stderr, "catdrop: the private key is in %s; keep it offline and backed up\n", path)
		fmt.Fprintf(os.Stderr, "catdrop: people trust your registry as: https://<where you serve it>#%s\n", priv.Public())
		return nil

	case "sign":
		if len(args) != 2 {
			return errors.New("usage: catdrop registry sign --key=<file> <nodes.json>")
		}
		priv, err := readKey()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		var nodes []registry.Node
		if err := json.Unmarshal(b, &nodes); err != nil {
			return fmt.Errorf("%s: want a JSON array of node entries: %w", args[1], err)
		}
		if max := int(registry.MaxValidity.Hours() / 24); *days < 1 || *days > max {
			return fmt.Errorf("--days must be between 1 and %d: clients refuse a list valid for longer", max)
		}
		now := time.Now().UTC().Truncate(time.Second)
		doc, err := registry.Sign(&registry.List{
			V:       registry.Version,
			Name:    *name,
			Issued:  now,
			Expires: now.AddDate(0, 0, *days),
			Nodes:   nodes,
		}, priv)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "catdrop: signed %s, valid until %s, for key %s\n",
			count(len(nodes), "node"), now.AddDate(0, 0, *days).Format("2006-01-02"), priv.Public())
		return write(doc)

	case "resign":
		if len(args) != 2 {
			return errors.New("usage: catdrop registry resign --key=<file> <registry.json>")
		}
		priv, err := readKey()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		doc, err := registry.AddSignature(b, priv)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "catdrop: added a signature by %s\n", priv.Public())
		return write(doc)

	case "verify":
		if len(args) != 2 {
			return errors.New("usage: catdrop registry verify <address>")
		}
		ref, err := registry.ParseRef(args[1])
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		doc, err := registry.Fetch(ctx, ref, nil)
		if err != nil {
			return err
		}
		list, err := registry.Verify(doc, ref.Keys, time.Now())
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "catdrop: %q is signed by a key you gave, lists %s, and is valid until %s\n",
			list.Name, count(len(list.Nodes), "node"), list.Expires.Format("2006-01-02"))
		return printNodes(list.Nodes, nil, false)

	default:
		return usageErr("registry", "unknown registry command %q", args[0])
	}
}
