package main

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/node"
	"github.com/kirillleventcov/catdrop/internal/registry"
)

// TestRefreshHopAllow: a node told its registries lets its hop extend to the
// other nodes they list, keeps what --hop-allow named, leaves out its own
// operator's machines, and holds on to the list it has when a registry
// cannot be read.
func TestRefreshHopAllow(t *testing.T) {
	dir := t.TempDir()
	n, err := node.Start(context.Background(), node.Config{
		Dev:       true,
		DataDir:   filepath.Join(dir, "node"),
		Listen:    "127.0.0.1:0",
		HopListen: "127.0.0.1:0",
		Name:      "mine",
		Operator:  "Me",
		Logf:      t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	key, err := registry.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	sign := func(nodes ...registry.Node) {
		t.Helper()
		doc, err := registry.Sign(&registry.List{
			V: registry.Version, Name: "test", Issued: now, Expires: now.Add(24 * time.Hour), Nodes: nodes,
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "registry.json"), doc, 0o600); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second) // a later list, so it is not a rollback
	}
	ref, err := registry.ParseRef(filepath.Join(dir, "registry.json") + "#" + key.Public().String())
	if err != nil {
		t.Fatal(err)
	}
	cache := &registry.Cache{Dir: filepath.Join(dir, "cache")}
	static := []string{"friend.example:443"}

	mine := registry.Node{Name: "mine", Operator: "Someone", Relay: "mine.example", Hop: "mine.example:8443"}
	mineToo := registry.Node{Name: "mine2", Operator: "me", Relay: "mine2.example", Hop: "mine2.example:8443"}
	other := registry.Node{Name: "other", Operator: "Them", Relay: "other.example", Hop: "other.example:8443", Broker: "https://other.example"}
	local := registry.Node{Name: "sneaky", Operator: "Mallory", Relay: "10.0.0.5", Hop: "169.254.169.254:80"}

	sign(mine, mineToo, other, local)
	refs := []registry.Ref{ref}
	at := time.Now()
	refreshHopAllow(context.Background(), n, cache, refs, static, false, at)
	got := n.HopAllow()
	for _, want := range []string{"friend.example:443", "other.example:443", "other.example:8443"} {
		if !slices.Contains(got, want) {
			t.Errorf("the hop does not extend to %s; its list is %q", want, got)
		}
	}
	// "mine" in the list is a node of that name somewhere else: its relay is
	// not this node's. So there is no operator of ours to leave out, and
	// what is left out is only what is not a public address.
	for _, not := range []string{"10.0.0.5:443", "169.254.169.254:80"} {
		if slices.Contains(got, not) {
			t.Errorf("the hop extends to %s, which it should not; its list is %q", not, got)
		}
	}

	// Listed under its own name and relay, the node leaves out its
	// operator's other machines.
	me := registry.Node{Name: "mine", Operator: "Me", Relay: n.Entry().Relay, Hop: n.Entry().Hop}
	sign(me, mineToo, other)
	refreshHopAllow(context.Background(), n, cache, refs, static, true, at)
	got = n.HopAllow()
	for _, not := range []string{"mine2.example:443", "mine2.example:8443"} {
		if slices.Contains(got, not) {
			t.Errorf("the hop extends to %s, a machine of its own operator; its list is %q", not, got)
		}
	}
	if !slices.Contains(got, "other.example:8443") {
		t.Errorf("the hop lost other.example:8443; its list is %q", got)
	}

	// A registry that stops verifying changes nothing while the copy kept
	// of its last good list is valid.
	if err := os.WriteFile(filepath.Join(dir, "registry.json"), []byte(`{"not":"a registry"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	refreshHopAllow(context.Background(), n, cache, refs, static, true, at)
	if after := n.HopAllow(); !slices.Equal(after, got) {
		t.Errorf("a broken registry changed the hop's list from %q to %q", got, after)
	}

	// Once that list has expired, nothing vouches for its nodes, and the
	// hop is back to what its operator named.
	refreshHopAllow(context.Background(), n, cache, refs, static, true, at.Add(72*time.Hour))
	if after := n.HopAllow(); !slices.Equal(after, static) {
		t.Errorf("with its registry's list expired the hop extends to %q, want only %q", after, static)
	}
}

// TestFlagsFromEnv: the environment fills in what the command line leaves
// out, and a value that does not parse names its variable.
func TestFlagsFromEnv(t *testing.T) {
	newSet := func() (*flag.FlagSet, *string, *string, *bool) {
		fs := flag.NewFlagSet("catnode", flag.ContinueOnError)
		return fs, fs.String("hop-listen", ":8443", ""), fs.String("operator", "", ""), fs.Bool("acme", false, "")
	}
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}

	fs, hop, operator, acme := newSet()
	if err := fs.Parse([]string{"--operator=Typed"}); err != nil {
		t.Fatal(err)
	}
	if err := flagsFromEnv(fs, env(map[string]string{
		"CATNODE_HOP_LISTEN": "", "CATNODE_OPERATOR": "Environment", "CATNODE_ACME": "true",
	})); err != nil {
		t.Fatal(err)
	}
	if *hop != "" || *operator != "Typed" || !*acme {
		t.Errorf("hop-listen %q, operator %q, acme %v; want \"\", \"Typed\", true", *hop, *operator, *acme)
	}

	fs, _, _, _ = newSet()
	err := flagsFromEnv(fs, env(map[string]string{"CATNODE_ACME": "maybe"}))
	if err == nil || !strings.Contains(err.Error(), "CATNODE_ACME") {
		t.Errorf("a bad value: %v; want an error naming CATNODE_ACME", err)
	}
}
