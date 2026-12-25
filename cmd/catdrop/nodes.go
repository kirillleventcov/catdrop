package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/human"
	"github.com/kirillleventcov/catdrop/internal/registry"
	"github.com/kirillleventcov/catdrop/internal/session"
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
		var pings map[string]registry.ProbeResult
		if args[0] == "ping" {
			results, err := n.TimeNodes(ctx, nodes)
			if err != nil {
				return err
			}
			pings = map[string]registry.ProbeResult{}
			for _, res := range results {
				pings[res.Name] = res
			}
		}
		return printNodes(nodes, pings, c.jsonMode)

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
		done("added %s, which lists %s", ref.URL, human.Count(len(nodes), "node"))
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
		done("removed %s", want)
		return nil

	default:
		return usageErr("nodes", "unknown nodes command %q", args[0])
	}
}

// pingedNode is a node in the output of 'nodes ping --json': its registry
// entry, and how it answered.
type pingedNode struct {
	registry.Node
	// LatencyMS is how long the relay took to answer. It is absent when the
	// relay did not, and Error says why.
	LatencyMS float64 `json:"latency_ms,omitempty"`
	Error     string  `json:"error,omitempty"`
}

// printNodes lists nodes on stdout. pings, if not nil, is how each answered.
func printNodes(nodes []registry.Node, pings map[string]registry.ProbeResult, asJSON bool) error {
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if pings == nil {
			return enc.Encode(nodes)
		}
		out := make([]pingedNode, len(nodes))
		for i, n := range nodes {
			out[i].Node = n
			if res := pings[n.Name]; res.Err != nil {
				out[i].Error = res.Err.Error()
			} else {
				out[i].LatencyMS = float64(res.Latency.Microseconds()) / 1000
			}
		}
		return enc.Encode(out)
	}

	yes := func(s string) string {
		if s == "" {
			return "no"
		}
		return "yes"
	}
	rows := [][]string{{"NAME", "OPERATOR", "WHERE", "RELAY", "HOP", "SHORT LINKS"}}
	if pings != nil {
		rows[0] = append(rows[0], "ANSWERS IN")
	}
	for _, n := range nodes {
		where := n.Country
		if where == "" {
			where = "-"
		}
		row := []string{n.Name, n.Operator, where, n.RelayAddr(), yes(n.Hop), yes(n.Broker)}
		if pings != nil {
			if res := pings[n.Name]; res.Err != nil {
				row = append(row, "no answer")
			} else {
				row = append(row, fmt.Sprintf("%d ms", max(1, res.Latency.Round(time.Millisecond).Milliseconds())))
			}
		}
		// A registry's text is its maintainer's, and the terminal is not.
		for i := range row {
			row[i] = session.Printable(row[i])
		}
		rows = append(rows, row)
	}
	table(newScreen(os.Stdout), rows)
	return nil
}

// table writes rows in columns, the first of them as a heading.
func table(s screen, rows [][]string) {
	wide := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			wide[i] = max(wide[i], cells(cell))
		}
	}
	for i, row := range rows {
		var line strings.Builder
		for j, cell := range row {
			if j < len(row)-1 {
				cell = pad(cell, wide[j]+2)
			}
			switch {
			case i == 0:
				cell = s.paint(dim, cell)
			case j == 0:
				cell = s.paint(bold, cell)
			}
			line.WriteString(cell)
		}
		fmt.Fprintln(s.w, line.String())
	}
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
		note("the private key is in %s; keep it offline and backed up", path)
		note("people trust your registry as: https://<where you serve it>#%s", priv.Public())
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
		done("signed %s, valid until %s, for key %s",
			human.Count(len(nodes), "node"), now.AddDate(0, 0, *days).Format("2006-01-02"), priv.Public())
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
		done("added a signature by %s", priv.Public())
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
		done("%q is signed by a key you gave, lists %s, and is valid until %s",
			list.Name, human.Count(len(list.Nodes), "node"), list.Expires.Format("2006-01-02"))
		return printNodes(list.Nodes, nil, false)

	default:
		return usageErr("registry", "unknown registry command %q", args[0])
	}
}
