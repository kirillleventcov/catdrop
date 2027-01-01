// Command catnode runs everything catdrop needs from a server, in one
// process, so that a volunteer with a VPS can give it to others: a DERP
// relay with STUN, a hop, the invitation broker, and optionally the browser
// app.
//
// It replaces running derper, cathop and the two Cloudflare Workers side by
// side. The relay forwards WireGuard ciphertext it cannot read; the broker
// holds sealed invitations it cannot open, in memory only; the hop extends
// connections to this node and to the targets --hop-allow lists, never to
// anything else. It keeps no access log, and logs nothing that names a
// client unless --verbose is given.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/node"
	"github.com/kirillleventcov/catdrop/internal/registry"
)

var (
	flagHostname   = flag.String("hostname", "", "the name clients reach this node by, which its certificate carries (required unless --dev)")
	flagACMEEmail  = flag.String("acme-email", "", "as --acme, giving Let's Encrypt this contact address")
	flagACME       = flag.Bool("acme", false, "get a certificate for --hostname from Let's Encrypt; this accepts its terms of service")
	flagACMEDir    = flag.String("acme-directory", "", "ask another ACME CA than Let's Encrypt, by its directory URL; https://acme-staging-v02.api.letsencrypt.org/directory is Let's Encrypt's own for trying things out")
	flagCert       = flag.String("cert", "", "TLS certificate chain for --hostname, PEM; reread when it changes")
	flagKey        = flag.String("key", "", "private key for --cert, PEM")
	flagDev        = flag.Bool("dev", false, "run on 127.0.0.1 with a self-signed certificate, for trying catdrop on one machine")
	flagDataDir    = flag.String("data-dir", "", "where the relay key, certificates and dev region file are kept (default "+defaultDataDir(false)+")")
	flagListen     = flag.String("listen", ":443", "HTTPS address for the relay, the broker and the web app (127.0.0.1:3340 with --dev)")
	flagHTTPListen = flag.String("http-listen", ":80", `plain HTTP address for ACME challenges, the captive-portal check and redirects; "" disables it (off with --dev)`)
	flagSTUNPort   = flag.Int("stun-port", 3478, "UDP port for STUN, on the host of --listen; -1 disables it")
	flagSTUNHost   = flag.String("stun-host", "", "address STUN listens on, if not the host of --listen; Fly.io needs fly-global-services here")
	flagHopListen  = flag.String("hop-listen", fmt.Sprintf(":%d", 8443), `address of the hop; "" disables it (127.0.0.1:8443 with --dev)`)
	flagHopAllow   = flag.String("hop-allow", "", "comma-separated host[:port] list of the other hops, relays and brokers the hop may extend to, besides this node; the port defaults to 443")
	flagRegistry   = flag.String("registry", "", "comma-separated addresses of the registries this node is listed in, each https://...#regkey:...; the hop then also extends to every node they list, kept up to date, so that clients can chain through it")
	flagHopPrivate = flag.Bool("hop-allow-private", false, "let the hop extend to loopback and private addresses, for testing; without it a listed name that resolves to one is refused (--dev implies it)")
	flagNoBroker   = flag.Bool("no-broker", false, "do not run the invitation broker")
	flagWebDir     = flag.String("web-dir", "", "serve the built browser app from this directory (web/public after 'bun run build')")
	flagName       = flag.String("name", "", "the node's name in its registry entry: up to 32 of a-z, 0-9 and '-' (default: made from --hostname)")
	flagOperator   = flag.String("operator", "", "who runs this node, for its registry entry")
	flagCountry    = flag.String("country", "", "where this node runs, as a two-letter ISO 3166 code, for its registry entry")
	flagVerbose    = flag.Bool("verbose", false, "log the relay's and the hop's per-connection messages; this writes clients' IP addresses")
)

func main() {
	flag.Usage = usage
	flag.Parse()
	envErr := flagsFromEnv(flag.CommandLine, os.LookupEnv)
	// Libraries log through the standard logger too (the STUN server
	// announces its port); make their lines look like ours.
	log.SetFlags(0)
	log.SetPrefix("catnode: ")

	err := envErr
	if err == nil {
		err = run()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "catnode: %v\n", err)
		os.Exit(1)
	}
}

// flagsFromEnv sets each flag that was not given on the command line from the
// environment, if it is there: --hop-listen from CATNODE_HOP_LISTEN, and so
// on. Containers and systemd's EnvironmentFile configure a node this way.
func flagsFromEnv(fs *flag.FlagSet, lookup func(string) (string, bool)) error {
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		name := "CATNODE_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		v, ok := lookup(name)
		if !ok || given[f.Name] {
			return
		}
		if err := fs.Set(f.Name, v); err != nil {
			errs = append(errs, fmt.Errorf("%s=%q: %w", name, v, err))
		}
	})
	return errors.Join(errs...)
}

func usage() {
	fmt.Fprint(os.Stderr, `catnode runs a catdrop relay, hop and invitation broker, and optionally the web app.

Usage:
  catnode --hostname=<name> --acme [flags]
  catnode --hostname=<name> --cert=<file> --key=<file> [flags]
  catnode --dev [flags]

Every flag can also be set in the environment: --hop-listen as
CATNODE_HOP_LISTEN, and so on. The command line wins.

Flags:
`)
	flag.PrintDefaults()
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "catnode: "+format+"\n", args...)
}

// defaultDataDir is where state lives unless --data-dir says otherwise. A
// dev node keeps its own, so trying catdrop never touches a real node's key.
func defaultDataDir(dev bool) string {
	var dir string
	switch runtime.GOOS {
	case "linux":
		if os.Geteuid() == 0 {
			dir = "/var/lib/catnode"
		} else if s := os.Getenv("XDG_STATE_HOME"); s != "" {
			dir = filepath.Join(s, "catnode")
		} else if h, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(h, ".local", "state", "catnode")
		}
	case "windows":
		if s := os.Getenv("LocalAppData"); s != "" {
			dir = filepath.Join(s, "catnode")
		}
	default:
		if c, err := os.UserConfigDir(); err == nil {
			dir = filepath.Join(c, "catnode")
		}
	}
	if dir == "" {
		dir = "catnode-data"
	}
	if dev {
		dir = filepath.Join(dir, "dev")
	}
	return dir
}

func run() error {
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flag.Arg(0))
	}
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })

	useACME := *flagACME || *flagACMEEmail != ""
	modes := 0
	for _, on := range []bool{*flagDev, useACME, *flagCert != "" || *flagKey != ""} {
		if on {
			modes++
		}
	}
	switch {
	case modes == 0:
		return errors.New("choose how to get a certificate: --acme (Let's Encrypt), --cert and --key, or --dev")
	case modes > 1:
		return errors.New("--dev, --acme and --cert/--key are alternatives; give one")
	case (*flagCert == "") != (*flagKey == ""):
		return errors.New("--cert and --key go together")
	case !*flagDev && *flagHostname == "":
		return errors.New("--hostname is required: the name clients reach this node by")
	case *flagDev && *flagHostname != "":
		return errors.New("--dev runs on 127.0.0.1; drop --hostname")
	case *flagACMEDir != "" && !useACME:
		return errors.New("--acme-directory says which CA to ask, but nothing asks one without --acme")
	case *flagSTUNPort < -1 || *flagSTUNPort == 0 || *flagSTUNPort > 65535:
		return fmt.Errorf("--stun-port=%d: want a port, or -1 to disable STUN", *flagSTUNPort)
	}

	listen, httpListen, hopListen := *flagListen, *flagHTTPListen, *flagHopListen
	if *flagDev {
		// Loopback unless told otherwise, so trying catdrop never offers
		// an open relay to the local network; the node refuses anything
		// else in dev mode anyway.
		if !set["listen"] {
			listen = "127.0.0.1:3340"
		}
		if !set["http-listen"] {
			httpListen = ""
		}
		if !set["hop-listen"] {
			hopListen = "127.0.0.1:8443"
		}
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("--listen: %w", err)
	}
	stunListen := ""
	if *flagSTUNPort > 0 {
		// Bound to the same host as --listen, as derper binds it.
		if *flagSTUNHost != "" {
			host = *flagSTUNHost
		}
		stunListen = net.JoinHostPort(host, strconv.Itoa(*flagSTUNPort))
	}

	var allow []string
	if *flagHopAllow != "" {
		if hopListen == "" {
			return errors.New("--hop-allow lists targets for the hop, but --hop-listen is empty")
		}
		if allow, err = hop.ParseList(*flagHopAllow); err != nil {
			return fmt.Errorf("--hop-allow: %w", err)
		}
	}

	name, operator := *flagName, *flagOperator
	if name == "" {
		if name = registry.NameFromHost(*flagHostname); *flagDev {
			name = "dev"
		}
	}
	if !registry.ValidName(name) {
		return fmt.Errorf("--name=%q: a node's name is 1 to 32 of a-z, 0-9 and '-', not starting with '-'", name)
	}
	if operator == "" && *flagDev {
		operator = "dev"
	}

	var refs []registry.Ref
	for _, s := range strings.Split(*flagRegistry, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if hopListen == "" {
			return errors.New("--registry keeps the hop's list up to date, but --hop-listen is empty")
		}
		ref, err := registry.ParseRef(s)
		if err != nil {
			return fmt.Errorf("--registry: %w", err)
		}
		refs = append(refs, ref)
	}

	dataDir := *flagDataDir
	if dataDir == "" {
		dataDir = defaultDataDir(*flagDev)
	}
	// Absolute, so the paths printed below can be pasted anywhere.
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	if useACME && httpListen == "" && !strings.HasSuffix(listen, ":443") {
		logf("WARNING: Let's Encrypt checks ports 80 and 443; with --http-listen empty and --listen not on 443, issuance will fail unless something forwards them here")
	}
	if operator == "" {
		logf("note: no --operator; a registry will want to know who runs this node")
	}
	if *flagVerbose {
		logf("WARNING: --verbose writes the IP address of everyone who connects. Do not keep this log.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	n, err := node.Start(ctx, node.Config{
		Hostname:         *flagHostname,
		DataDir:          dataDir,
		Dev:              *flagDev,
		CertFile:         *flagCert,
		KeyFile:          *flagKey,
		ACME:             useACME,
		ACMEEmail:        *flagACMEEmail,
		ACMEDirectoryURL: *flagACMEDir,
		Listen:           listen,
		HTTPListen:       httpListen,
		STUNListen:       stunListen,
		HopListen:        hopListen,
		HopAllow:         allow,
		HopAllowPrivate:  *flagHopPrivate,
		DisableBroker:    *flagNoBroker,
		WebDir:           *flagWebDir,
		Name:             name,
		Operator:         operator,
		Country:          *flagCountry,
		Verbose:          *flagVerbose,
		Logf:             logf,
	})
	if err != nil {
		return err
	}
	report(n, dataDir)
	if len(refs) > 0 {
		go followRegistries(ctx, n, refs, allow, filepath.Join(dataDir, "registries"), *flagDev || *flagHopPrivate)
	}

	<-n.Done()
	if err := n.Err(); err != nil {
		return err
	}
	logf("stopped")
	return nil
}

// registryRefresh is how often the hop's list is brought up to date with the
// registries. A node added to a registry can be chained to through this one
// within that long.
const registryRefresh = time.Hour

// followRegistries keeps the hop extending to every node the registries
// list, besides what --hop-allow names, until ctx ends.
//
// A registry that cannot be fetched or does not verify changes nothing: the
// list in force stays, and the next round tries again. The hop never fails
// open, and it never forgets its neighbours because a web server was down.
func followRegistries(ctx context.Context, n *node.Node, refs []registry.Ref, static []string, cacheDir string, private bool) {
	cache := &registry.Cache{Dir: cacheDir}
	for {
		refreshHopAllow(ctx, n, cache, refs, static, private, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(registryRefresh):
		}
	}
}

// refreshHopAllow is one round of followRegistries: it sets the hop's list to
// what --hop-allow named and what the registries list as of now.
//
// A registry that cannot be fetched still counts through the copy of its
// list kept on disk, for as long as that list is valid. One with no valid
// list, fetched or kept, counts for nothing: a list that has expired has
// stopped vouching for the nodes in it, and the hop stops extending to them.
// private keeps targets on addresses that are not public, for a test network.
func refreshHopAllow(ctx context.Context, n *node.Node, cache *registry.Cache, refs []registry.Ref, static []string, private bool, now time.Time) {
	self := n.Entry()
	listed := false
	set := map[string]bool{}
	for _, ref := range refs {
		list, err := cache.Update(ctx, ref, nil, now)
		if err != nil {
			logf("WARNING: registry %s: %v", ref.URL, err)
		}
		if list == nil {
			continue
		}
		// Given this node's own name, the targets leave out its operator's
		// other machines, which no client following the rules would chain
		// to from here. Another registry's node of the same name is not
		// this one, and names no operator to leave out.
		name := ""
		if me, ok := registry.Lookup(list.Nodes, self.Name); ok && strings.EqualFold(me.RelayAddr(), registry.Node{Relay: self.Relay}.RelayAddr()) {
			name, listed = self.Name, true
		}
		targets := registry.HopTargets
		if private {
			targets = registry.HopTargetsLocal
		}
		ts, err := targets(list.Nodes, name)
		if err != nil {
			logf("WARNING: registry %s: %v", ref.URL, err)
			continue
		}
		for _, t := range ts {
			set[t] = true
		}
	}
	fromRegistries := make([]string, 0, len(set))
	for t := range set {
		fromRegistries = append(fromRegistries, t)
	}
	sort.Strings(fromRegistries)
	if err := n.SetHopAllow(append(append([]string(nil), static...), fromRegistries...)); err != nil {
		logf("WARNING: could not update the hop's list from the registries: %v", err)
		return
	}
	if listed {
		logf("hop now extends to %d addresses from the registries", len(fromRegistries))
	} else {
		logf("hop now extends to %d addresses from the registries (this node, %q, is not listed in them yet)", len(fromRegistries), self.Name)
	}
}

// report says what is running, prints the registry entry as the one line on
// stdout, and in dev mode how to try it.
func report(n *node.Node, dataDir string) {
	e := n.Entry()
	origin := "https://" + e.Relay
	logf("state in %s", dataDir)
	stun := "no STUN"
	if a := n.STUNAddr(); a != nil {
		stun = "STUN on " + a.String() + "/udp"
	}
	logf("relay on %s (%s/derp, WebSockets included), %s", n.Addr(), origin, stun)
	if a := n.HTTPAddr(); a != nil {
		what := "redirects to HTTPS and the captive-portal check"
		if *flagACME || *flagACMEEmail != "" {
			what += ", and ACME challenges"
		}
		logf("plain HTTP on %s: %s", a, what)
	}
	if a := n.HopAddr(); a != nil {
		targets := append([]string{"this node"}, n.HopAllow()...)
		logf("hop on %s, extending to %s", a, strings.Join(targets, ", "))
	}
	if e.Broker != "" {
		logf("invitation broker at %s/api/i (held in memory; a restart drops pending links)", e.Broker)
	}
	if *flagWebDir != "" {
		logf("web app from %s at %s/", *flagWebDir, origin)
	}
	b, err := json.Marshal(e)
	if err == nil {
		asListed := registry.Node{Name: e.Name, Operator: e.Operator, Country: e.Country,
			Relay: e.Relay, STUNPort: e.STUNPort, Hop: e.Hop, Broker: e.Broker}
		switch err := asListed.Validate(); {
		case *flagDev:
			logf("registry entry, as a registry would list this node (a dev node is only reachable from this machine):")
		case err != nil:
			logf("WARNING: a registry would not accept this node's entry as it is: %v", err)
		default:
			logf("registry entry (send the next line to a registry maintainer to get listed):")
		}
		fmt.Println(string(b))
	}

	if *flagDev {
		region, cert := n.RegionFile(), n.DevCertFile()
		logf(`dev mode: try it in two more terminals.

  Sender:
    catdrop send --relay-region=@%[1]s --broker=%[3]s --ca=%[2]s <file or folder>

  Recipient, with the link that prints:
    catdrop get --ca=%[2]s '<link>'

  Or save the three settings once, and leave the flags off from then on:
    catdrop config set relay-region %[1]s
    catdrop config set broker %[3]s
    catdrop config set ca %[2]s

  --ca is needed because this node's certificate is self-signed: the file
  holds it. The hop is at %[4]s, for --hops.

  In a browser, open %[3]s once and accept the certificate: the relay's
  WebSockets, the broker and (with --web-dir) the app are all on that origin.`,
			region, cert, origin, hopOrNone(n))
	}
}

func hopOrNone(n *node.Node) string {
	if a := n.HopAddr(); a != nil {
		return a.String()
	}
	return "<no hop: --hop-listen is empty>"
}
