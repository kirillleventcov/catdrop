package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/config"
	"github.com/kirillleventcov/catdrop/internal/node"
)

// asCLI is set in the environment of the test binary when it is to behave as
// catdrop itself. The privacy modes are switched on for a whole process and
// cannot be switched off, so the tests below run every command the way a
// person would: as a process of its own.
const asCLI = "CATDROP_TEST_AS_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(asCLI) == "1" {
		main() // exits non-zero itself when the command fails
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestParseInterleaved(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    []string
		private bool
		to      int
	}{
		{[]string{"a", "b"}, []string{"a", "b"}, false, 1},
		{[]string{"--private", "a"}, []string{"a"}, true, 1},
		{[]string{"a", "--private"}, []string{"a"}, true, 1},
		{[]string{"a", "--to=3", "b", "--private", "c"}, []string{"a", "b", "c"}, true, 3},
		{[]string{"a", "--to", "3", "b"}, []string{"a", "b"}, false, 3},
		{[]string{"--", "--private"}, []string{"--private"}, false, 1},
		{[]string{"a", "--", "-b", "--to=3"}, []string{"a", "-b", "--to=3"}, false, 1},
		{nil, nil, false, 1},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		private := fs.Bool("private", false, "")
		to := fs.Int("to", 1, "")
		got, err := parseInterleaved(fs, tc.args)
		if err != nil {
			t.Errorf("%q: %v", tc.args, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) || *private != tc.private || *to != tc.to {
			t.Errorf("%q: got %q private=%v to=%d, want %q private=%v to=%d",
				tc.args, got, *private, *to, tc.want, tc.private, tc.to)
		}
	}

	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseInterleaved(fs, []string{"a", "--nope"}); err == nil {
		t.Error("an unknown flag after an argument was accepted")
	}
}

// TestNetworkMerge: a flag wins over a saved setting, and a setting fills in
// what no flag said.
func TestNetworkMerge(t *testing.T) {
	saved := &config.Config{
		Relay:      []string{"saved.example"},
		Broker:     "https://saved.example",
		Registries: []string{"https://r.example/n.json#regkey:x"},
		Hops:       []string{"h1.example", "h2.example"},
		Via:        "socks5://127.0.0.1:9050",
		CA:         "/saved/ca.pem",
	}
	parse := func(args ...string) *common {
		t.Helper()
		var c common
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		c.register(fs, true)
		if _, err := parseInterleaved(fs, args); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		return &c
	}

	n, err := parse().network(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(n.Relay, saved.Relay) || n.Broker != saved.Broker || n.CA != saved.CA {
		t.Errorf("the saved settings were not used: %+v", n)
	}
	if n.Private || len(n.Hops) != 0 || n.Via != "" {
		t.Errorf("saved hops and a saved proxy apply to private transfers only, got %+v", n)
	}

	n, err = parse("--private").network(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !n.Private || !reflect.DeepEqual(n.Hops, saved.Hops) || n.Via != saved.Via {
		t.Errorf("--private did not bring in the saved hops and proxy: %+v", n)
	}

	n, err = parse("--relay=a.example,b.example", "--broker=none", "--hops=x.example", "--ca=/flag/ca.pem").network(saved)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(n.Relay, []string{"a.example", "b.example"}) || n.Broker != "none" ||
		!reflect.DeepEqual(n.Hops, []string{"x.example"}) || n.CA != "/flag/ca.pem" {
		t.Errorf("the flags did not win: %+v", n)
	}

	n, err = parse("--relay-region=/tmp/region.json").network(saved)
	if err != nil {
		t.Fatal(err)
	}
	if n.RelayRegion != "@/tmp/region.json" || len(n.Relay) != 0 {
		t.Errorf("--relay-region did not replace the saved relay: %+v", n)
	}

	always := &config.Config{Private: true}
	if n, _ = parse().network(always); !n.Private {
		t.Error("the saved 'private' setting was ignored")
	}
	if n, _ = parse("--private=false").network(always); n.Private {
		t.Error("--private=false did not override the saved setting")
	}

	if _, err := parse("--relay=a.example", "--relay-region=/x").network(saved); err == nil {
		t.Error("--relay with --relay-region was accepted")
	}
}

// cli runs catdrop as a person would, with a home directory of its own.
type cli struct {
	t    *testing.T
	home string
	cfg  string
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	home := t.TempDir()
	return &cli{t: t, home: home, cfg: filepath.Join(home, "config.json")}
}

func (c *cli) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(),
		asCLI+"=1",
		"HOME="+c.home,
		"XDG_CONFIG_HOME="+filepath.Join(c.home, "config"),
		"XDG_CACHE_HOME="+filepath.Join(c.home, "cache"),
		"XDG_DATA_HOME="+filepath.Join(c.home, "data"),
	)
	// A child that outlives its test would hold the test binary's pipes
	// open; when the context ends, ask first, then insist.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// run runs one command to its end and returns what it printed.
func (c *cli) run(args ...string) (stdout, stderr string, err error) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := c.command(ctx, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func (c *cli) must(args ...string) (stdout, stderr string) {
	c.t.Helper()
	stdout, stderr, err := c.run(args...)
	if err != nil {
		c.t.Fatalf("catdrop %s: %v\n%s", strings.Join(args, " "), err, stderr)
	}
	return stdout, stderr
}

// background is a command left running: a sender, usually.
type background struct {
	t      *testing.T
	cmd    *exec.Cmd
	cancel context.CancelFunc
	lines  chan string
	stdin  io.WriteCloser

	mu     sync.Mutex
	stderr bytes.Buffer
	waited chan struct{}
	err    error
}

// start runs a command and returns once it has begun. Its stdout is read a
// line at a time through next.
func (c *cli) start(args ...string) *background {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	b := &background{t: c.t, cancel: cancel, lines: make(chan string, 256), waited: make(chan struct{})}
	b.cmd = c.command(ctx, args...)
	b.cmd.Stderr = &lockedWriter{mu: &b.mu, w: &b.stderr}
	stdout, err := b.cmd.StdoutPipe()
	if err != nil {
		c.t.Fatal(err)
	}
	if b.stdin, err = b.cmd.StdinPipe(); err != nil {
		c.t.Fatal(err)
	}
	if err := b.cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			b.lines <- sc.Text()
		}
		close(b.lines)
		b.err = b.cmd.Wait()
		close(b.waited)
	}()
	c.t.Cleanup(func() {
		cancel()
		<-b.waited
	})
	return b
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (b *background) errText() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stderr.String()
}

// next returns the command's next line of output.
func (b *background) next() string {
	b.t.Helper()
	select {
	case line, ok := <-b.lines:
		if !ok {
			b.t.Fatalf("the command ended before printing another line\n%s", b.errText())
		}
		return line
	case <-time.After(60 * time.Second):
		b.t.Fatalf("no output in a minute\n%s", b.errText())
	}
	return ""
}

// event reads JSON events until one of the given kind, and returns it.
func (b *background) event(kind string) map[string]any {
	b.t.Helper()
	for {
		line := b.next()
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			b.t.Fatalf("not a JSON event: %q", line)
		}
		if ev["event"] == kind {
			return ev
		}
		if ev["event"] == "end" {
			b.t.Fatalf("the command ended (%v: %v) before a %q event\n%s", ev["reason"], ev["message"], kind, b.errText())
		}
	}
}

func (b *background) send(msg string) {
	b.t.Helper()
	if _, err := io.WriteString(b.stdin, msg+"\n"); err != nil {
		b.t.Fatalf("writing to the command: %v", err)
	}
}

// wait waits for the command to end by itself and returns its error.
func (b *background) wait() error {
	b.t.Helper()
	go func() {
		for range b.lines {
		}
	}()
	select {
	case <-b.waited:
		return b.err
	case <-time.After(60 * time.Second):
		b.t.Fatalf("the command did not end\n%s", b.errText())
	}
	return nil
}

// network is three nodes on this machine, each with its own operator, and a
// registry that lists them: the smallest network a private transfer can use,
// since its two hops and its relay are three different parties.
type network struct {
	nodes []*node.Node
	logs  []*nodeLog
	ref   string // the registry's address, with its key
	ca    string // the nodes' certificates, which nothing else vouches for
}

type nodeLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *nodeLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// hopUses counts the connections the node's hop extended.
func (l *nodeLog) hopUses() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.HasPrefix(line, "hop: ") && !strings.Contains(line, "refused") && !strings.Contains(line, "could not") {
			n++
		}
	}
	return n
}

func startNetwork(t *testing.T, c *cli) *network {
	t.Helper()
	dir := t.TempDir()
	nw := &network{}
	var entries []node.Entry
	var certs []byte
	for i := range 3 {
		lg := &nodeLog{}
		n, err := node.Start(context.Background(), node.Config{
			Dev:        true,
			DataDir:    filepath.Join(dir, fmt.Sprintf("node%d", i)),
			Listen:     "127.0.0.1:0",
			STUNListen: "127.0.0.1:0",
			HopListen:  "127.0.0.1:0",
			Name:       fmt.Sprintf("node%d", i),
			Operator:   fmt.Sprintf("Operator %d", i),
			Verbose:    true, // so that the hop says what it extended
			Logf:       lg.logf,
		})
		if err != nil {
			t.Fatalf("starting node %d: %v", i, err)
		}
		t.Cleanup(func() { n.Close() })
		nw.nodes, nw.logs = append(nw.nodes, n), append(nw.logs, lg)
		entries = append(entries, n.Entry())
		pem, err := os.ReadFile(n.DevCertFile())
		if err != nil {
			t.Fatal(err)
		}
		certs = append(certs, pem...)
	}
	// Each hop extends to the other nodes' relays and hops. A node on the
	// internet takes this list from the registry; these are on the loopback
	// address, which a list from a registry never opens a hop to.
	for i, n := range nw.nodes {
		var allow []string
		for j, e := range entries {
			if i != j {
				allow = append(allow, e.Relay, e.Hop)
			}
		}
		if err := n.SetHopAllow(allow); err != nil {
			t.Fatal(err)
		}
	}

	nw.ca = filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(nw.ca, certs, 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	listFile, keyFile, regFile := filepath.Join(dir, "nodes.json"), filepath.Join(dir, "registry.key"), filepath.Join(dir, "registry.json")
	if err := os.WriteFile(listFile, list, 0o600); err != nil {
		t.Fatal(err)
	}

	// The registry is made with the commands a maintainer would run.
	pub, _ := c.must("registry", "keygen", "--out="+keyFile)
	pub = strings.TrimSpace(pub)
	if !strings.HasPrefix(pub, "regkey:") {
		t.Fatalf("keygen printed %q, want the public key", pub)
	}
	signed, _ := c.must("registry", "sign", "--key="+keyFile, "--name=Test network", listFile)
	if err := os.WriteFile(regFile, []byte(signed), 0o600); err != nil {
		t.Fatal(err)
	}
	nw.ref = regFile + "#" + pub
	c.must("registry", "verify", nw.ref)
	return nw
}

// use points a person's catdrop at the network, as its instructions say to.
func (nw *network) use(c *cli) {
	c.t.Helper()
	c.must("nodes", "--config="+c.cfg, "add", nw.ref)
	c.must("config", "--config="+c.cfg, "set", "ca", nw.ca)
}

// tree writes a few files, one of them several chunks long and one nested,
// and returns the directory they are in.
func tree(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "album")
	big := make([]byte, 2<<20+12345)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"big.bin":         big,
		"notes.txt":       []byte("hello\n"),
		"2024/summer.jpg": big[:70_000],
		"empty":           nil,
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// sameTree fails the test unless got holds exactly want's files.
func sameTree(t *testing.T, want, got string) {
	t.Helper()
	read := func(root string) map[string]string {
		out := map[string]string{}
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			out[filepath.ToSlash(rel)] = string(b)
			return nil
		})
		if err != nil {
			t.Fatalf("reading %s: %v", root, err)
		}
		return out
	}
	w, g := read(want), read(got)
	for name, data := range w {
		switch have, ok := g[name]; {
		case !ok:
			t.Errorf("%s did not arrive", name)
		case have != data:
			t.Errorf("%s arrived with different contents (%d bytes, want %d)", name, len(have), len(data))
		}
	}
	for name := range g {
		if _, ok := w[name]; !ok {
			t.Errorf("%s arrived and was never sent", name)
		}
	}
}

// TestPublicNetwork is the whole thing, as someone would use it: a registry
// of nodes, and then send and get with nothing else said.
func TestPublicNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("starts three nodes and runs real transfers")
	}
	sender, recipient := newCLI(t), newCLI(t)
	nw := startNetwork(t, sender)
	nw.use(sender)
	nw.use(recipient)
	src := tree(t)

	t.Run("nodes", func(t *testing.T) {
		out, _ := sender.must("nodes", "--config="+sender.cfg)
		for i := range nw.nodes {
			if !strings.Contains(out, fmt.Sprintf("node%d", i)) || !strings.Contains(out, fmt.Sprintf("Operator %d", i)) {
				t.Errorf("node %d is missing from the list:\n%s", i, out)
			}
		}
	})

	t.Run("send and get", func(t *testing.T) {
		s := sender.start("send", "--config="+sender.cfg, src)
		link := s.next()
		if !strings.HasPrefix(link, "https://127.0.0.1:") || !strings.Contains(link, "/i/") || !strings.Contains(link, "#") {
			t.Fatalf("with a node's broker the invitation should be a short link, got %q", link)
		}
		dst := t.TempDir()
		_, errText := recipient.must("get", "--config="+recipient.cfg, "--yes", link, dst)
		sameTree(t, src, filepath.Join(dst, "album"))
		if err := s.wait(); err != nil {
			t.Errorf("the sender should end by itself once its one recipient has everything: %v\n%s", err, s.errText())
		}
		for _, text := range []string{errText, s.errText()} {
			if strings.Contains(text, "relay-only") {
				t.Errorf("a plain transfer was routed as a private one:\n%s", text)
			}
		}

		// The link was for one person, and that person has been.
		if _, errText, err := newCLI(t).run("get", "--yes", "--ca="+nw.ca, link, t.TempDir()); err == nil {
			t.Errorf("a second person opened a link meant for one:\n%s", errText)
		}
	})

	t.Run("private", func(t *testing.T) {
		before := make([]int, len(nw.logs))
		for i, l := range nw.logs {
			before[i] = l.hopUses()
		}
		s := sender.start("send", "--private", "--config="+sender.cfg, src)
		link := s.next()
		dst := t.TempDir()
		_, errText := recipient.must("get", "--private", "--config="+recipient.cfg, "--yes", link, dst)
		sameTree(t, src, filepath.Join(dst, "album"))
		if err := s.wait(); err != nil {
			t.Errorf("the sender: %v\n%s", err, s.errText())
		}

		// Both sides went through two hops, and said so.
		for who, text := range map[string]string{"sender": s.errText(), "recipient": errText} {
			if !strings.Contains(text, "relay-only through 127.0.0.1:") {
				t.Errorf("the %s did not report a route through hops:\n%s", who, text)
			}
			if strings.Contains(text, "warning") || strings.Contains(text, "WARNING") {
				t.Errorf("the %s was warned of something:\n%s", who, text)
			}
		}
		// The relay is whichever node served the link. Its operator must
		// not also have been a hop, or it would see both ends.
		relay, used := -1, 0
		for i, n := range nw.nodes {
			if strings.HasPrefix(link, n.Entry().Broker+"/") {
				relay = i
			}
			if nw.logs[i].hopUses() > before[i] {
				used++
			}
		}
		if relay < 0 {
			t.Fatalf("the link %q is not from one of the nodes", link)
		}
		if nw.logs[relay].hopUses() > before[relay] {
			t.Errorf("node%d relayed the transfer and was also used as a hop", relay)
		}
		if used != 2 {
			t.Errorf("%d nodes were used as hops, want the 2 that are not the relay", used)
		}
	})

	t.Run("anyone, as events", func(t *testing.T) {
		s := sender.start("send", "--json", "--control", "--anyone", "--config="+sender.cfg, filepath.Join(src, "notes.txt"))
		inv := s.event("invitation")
		if inv["anyone"] != true {
			t.Errorf("the invitation event does not say it is for anyone: %v", inv)
		}
		link, _ := inv["invitation"].(string)
		for i := range 2 {
			dst := t.TempDir()
			r := newCLI(t)
			// The invitation goes in the environment, where another
			// user of the machine cannot read it.
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			cmd := r.command(ctx, "get", "--json", "--control", "--ca="+nw.ca, "-")
			cmd.Env = append(cmd.Env, invitationEnv+"="+link)
			stdin, _ := cmd.StdinPipe()
			var out bytes.Buffer
			cmd.Stdout = &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(stdin, `{"cmd":"accept","dir":%q}`+"\n", dst)
			err := cmd.Wait()
			cancel()
			if err != nil {
				t.Fatalf("recipient %d: %v\n%s", i, err, out.String())
			}
			if !strings.Contains(out.String(), `"event":"end"`) || !strings.Contains(out.String(), `"reason":"complete"`) {
				t.Errorf("recipient %d did not end complete:\n%s", i, out.String())
			}
			if b, err := os.ReadFile(filepath.Join(dst, "notes.txt")); err != nil || string(b) != "hello\n" {
				t.Errorf("recipient %d got %q, %v", i, b, err)
			}
		}
		// An offer to anyone never completes; it runs until stopped.
		s.send(`{"cmd":"stop"}`)
		if end := s.event("end"); end["reason"] != "interrupted" {
			t.Errorf("a stopped offer ended as %v", end)
		}
		if err := s.wait(); err != nil {
			t.Errorf("a stopped sender should exit cleanly: %v", err)
		}
	})

	t.Run("inbox and put", func(t *testing.T) {
		box := t.TempDir()
		s := sender.start("inbox", "--config="+sender.cfg, box)
		link := s.next()
		if _, errText, err := recipient.run("get", "--config="+recipient.cfg, "--yes", link, t.TempDir()); err == nil ||
			!strings.Contains(errText, "put") {
			t.Errorf("get on a drop box should fail and point to put: %v\n%s", err, errText)
		}
		recipient.must("put", "--config="+recipient.cfg, link, src)
		if err := s.wait(); err != nil {
			t.Errorf("the inbox: %v\n%s", err, s.errText())
		}
		sameTree(t, src, filepath.Join(box, "album"))
	})
}

func TestUsageErrors(t *testing.T) {
	c := newCLI(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"send", "--config=" + c.cfg}, "what to send"},
		{[]string{"send", "--config=" + c.cfg, "--relay=relay.example", filepath.Join(c.home, "missing.txt")}, "missing.txt"},
		{[]string{"send", "--config=" + c.cfg, "--bogus", "x"}, "bogus"},
		{[]string{"get", "--config=" + c.cfg, ""}, "no invitation"},
		{[]string{"get", "--config=" + c.cfg, "--yes", "catdrop1_abc"}, "not a whole invitation"},
		{[]string{"get", "--config=" + c.cfg, "--yes", "hello"}, "not an invitation"},
		{[]string{"get", "--config=" + c.cfg}, "invitation"},
		{[]string{"frobnicate"}, "frobnicate"},
		{[]string{"registry", "sign", "--key=/nonexistent", "/nonexistent"}, "nonexistent"},
	} {
		_, errText, err := c.run(tc.args...)
		if err == nil {
			t.Errorf("catdrop %s succeeded", strings.Join(tc.args, " "))
			continue
		}
		if !strings.Contains(errText, tc.want) {
			t.Errorf("catdrop %s: the message does not mention %q:\n%s", strings.Join(tc.args, " "), tc.want, errText)
		}
		if strings.Count(errText, "\n") > 4 {
			t.Errorf("catdrop %s: a mistake should get a short answer, not the manual:\n%s", strings.Join(tc.args, " "), errText)
		}
		if strings.Contains(errText, "goroutine ") || strings.Contains(errText, "panic") {
			t.Errorf("catdrop %s crashed:\n%s", strings.Join(tc.args, " "), errText)
		}
	}

	// With no relay and no registry, the message says how to get one.
	f := filepath.Join(c.home, "f.txt")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errText, err := c.run("send", "--config="+c.cfg, f)
	if err == nil || !strings.Contains(errText, "catdrop nodes add") {
		t.Errorf("send with nothing configured should explain what to do: %v\n%s", err, errText)
	}

	// A program reading events gets an end to them whatever went wrong,
	// including before there was anything to report, and on one line.
	for _, args := range [][]string{
		{"send", "--json", "--config=" + c.cfg, "--bogus", "x"},
		{"send", "--json", "--config=" + c.cfg, "--relay=relay.example", filepath.Join(c.home, "missing.txt")},
		{"send", "--json", "--config=" + c.cfg, f},
	} {
		out, _, err := c.run(args...)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		var ev struct{ Event, Reason, Message, Code string }
		if jerr := json.Unmarshal([]byte(lines[len(lines)-1]), &ev); err == nil || jerr != nil ||
			ev.Event != "end" || ev.Reason != "error" || ev.Message == "" {
			t.Errorf("catdrop %s: last line of output is not an end event: %v\n%s", strings.Join(args, " "), err, out)
		}
	}

	if out, _, err := c.run("version"); err != nil || strings.TrimSpace(out) == "" {
		t.Errorf("version: %q, %v", out, err)
	}
	if out, _, err := c.run("--help"); err != nil || !strings.Contains(out, "catdrop send") {
		t.Errorf("--help: %v\n%s", err, out)
	}
	// Help for one command is that command's, and is not a failure.
	if _, errText, err := c.run("send", "--help"); err != nil || !strings.Contains(errText, "--private") {
		t.Errorf("send --help: %v\n%s", err, errText)
	}
}
