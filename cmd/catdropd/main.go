// Command catdropd is catdrop's sender: it offers files (or accepts them) over a
// tailcat tunnel and prints an invitation for one recipient.
//
// It binds nothing on the host's real interfaces. The only way in is the
// tunnel, and the only thing served inside it is one TCP port.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kirillleventcov/catdrop/internal/dropfs"
	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/invite"
	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/via"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// drainTimeout bounds the wait for peers to acknowledge the final FIN.
//
// The whole TCP stack runs in this process, so exiting right after closing a
// connection can discard the FIN before it is transmitted and leave the
// recipient waiting for an EOF that never arrives. The bound is there in case
// the peer is simply gone.
const drainTimeout = 10 * time.Second

var (
	flagRelay    = flag.String("relay", "", "hostname of your DERP relay, e.g. derp.example.com (required unless --identity or --relay-region is given)")
	flagRegion   = flag.String("relay-region", "", "instead of --relay: a DERP region as JSON (a tailcfg.DERPRegion), or @path to a file holding one; for several relays in one region, or a local 'derper --dev' relay")
	flagPort     = flag.Uint("port", 8080, "TCP port to serve inside the tunnel")
	flagExpire   = flag.Duration("expire", 30*time.Minute, "exit after this long, whether or not a transfer happened; the invitation dies with the process")
	flagReceive  = flag.String("receive", "", "receive mode: accept files into this directory instead of sending")
	flagOnce     = flag.Bool("once", false, "exit as soon as the transfer completes")
	flagAllow    = flag.String("allow", "", "comma-separated recipient public keys to allow from the very first handshake (see 'catdrop key')")
	flagNoLock   = flag.Bool("no-lock", false, "do not bind the invitation to the first client that presents the secret")
	flagVerbose  = flag.Bool("verbose", false, "enable tailcat's own logging; this writes peer public keys and IP addresses to your terminal and any log you capture")
	flagIdentity = flag.String("identity", "", "path to a saved tailcat keyfile to reuse; the address it produces is STABLE, so old invitations keep working (see --i-understand-saved-keys)")
	flagIUnder   = flag.Bool("i-understand-saved-keys", false, "required with --identity: acknowledge that a saved key makes the address reusable across runs")
	flagHint     = flag.String("hint", "", "short description shown to the recipient before they connect; visible to anyone holding the whole link")
	flagRelOnly  = flag.Bool("relay-only", false, "send everything through the relay and never tell the recipient this machine's IP addresses; the relay still sees them")
	flagVia      = flag.String("via", "", "reach the relay and the broker through this SOCKS5 proxy, e.g. socks5://127.0.0.1:9050 for Tor, so they see its address instead of this machine's; requires --relay-only")
	flagHops     = flag.String("hops", "", "reach the relay and the broker through these cathop hops in order, e.g. hop1.example,hop2.example (port 443 unless given), so that no one machine sees both this machine's address and the relay; requires --relay-only, and with --via the first hop is reached through the proxy")

	flagBroker  = flag.String("broker", "", "broker base URL, e.g. https://catdrop.example; if unset, a direct invitation is printed instead")
	flagTTL     = flag.Duration("ttl", 1*time.Hour, "how long the broker keeps the invitation")
	flagMaxUses = flag.Int("max-uses", 1, "how many times the invitation may be fetched from the broker")
)

func main() {
	flag.Usage = usage
	flag.Parse()

	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "catdropd: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `catdropd offers files over an end-to-end encrypted tunnel.

Usage:
  catdropd --relay=derp.example.com [flags] <file>...
  catdropd --relay=derp.example.com --receive=<dir> [flags]

Flags:
`)
	flag.PrintDefaults()
	fmt.Fprint(os.Stderr, `
The invitation stops working when catdropd exits. That is the real revocation:
the token has no expiry and cannot be revoked, so --expire and process exit
are what bound it.
`)
}

func run() error {
	logf := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "catdropd: "+format+"\n", args...)
	}

	if *flagExpire <= 0 {
		return errors.New("--expire must be positive: it is the only bound on how long the invitation lives")
	}
	if *flagPort == 0 || *flagPort > 65535 {
		return fmt.Errorf("--port %d is out of range", *flagPort)
	}
	for _, f := range []struct{ name, val string }{{"--via", *flagVia}, {"--hops", *flagHops}} {
		if f.val != "" && !*flagRelOnly {
			return fmt.Errorf("%s requires --relay-only: without it the recipient is told this machine's addresses, "+
				"so hiding them from the relay would achieve little", f.name)
		}
	}
	// One route carries both the relay connection and the broker requests:
	// through the proxy, then along the hops.
	var dial transport.DialFunc
	var proxy *via.Proxy
	if *flagVia != "" {
		var err error
		if proxy, err = via.Parse(*flagVia); err != nil {
			return err
		}
		dial = proxy.DialContext
	}
	var hops []string
	if *flagHops != "" {
		var err error
		if hops, err = hop.ParseList(*flagHops); err != nil {
			return fmt.Errorf("--hops: %w", err)
		}
		c := &hop.Chain{Hops: hops, Dial: dial}
		dial = c.DialContext
	}

	// Build what we are offering before starting anything, so a bad path
	// fails before a token exists.
	var (
		manifest *wire.Manifest
		sources  []dropfs.Source
		outDir   string
		err      error
	)
	if *flagReceive != "" {
		if flag.NArg() > 0 {
			return errors.New("--receive takes no file arguments")
		}
		outDir = *flagReceive
		fi, err := os.Stat(outDir)
		if err != nil {
			return fmt.Errorf("--receive: %w", err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("--receive: %s is not a directory", outDir)
		}
		manifest = dropfs.ReceiveManifest()
	} else {
		if flag.NArg() == 0 {
			usage()
			return errors.New("no files given")
		}
		manifest, sources, err = dropfs.BuildManifest(flag.Args())
		if err != nil {
			return err
		}
		logf("offering %d file(s), %s total", len(sources), humanBytes(manifest.TotalSize))
	}

	identity, err := loadIdentity()
	if err != nil {
		return err
	}

	allowed, err := parseAllowed(*flagAllow)
	if err != nil {
		return err
	}

	if *flagVerbose {
		logf("WARNING: --verbose enables tailcat's logging, which writes peer public keys " +
			"and IP addresses to stderr. Do not capture this into a log you keep.")
	}
	var brokerClient *http.Client
	if *flagRelOnly {
		if err := transport.EnableRelayOnly(); err != nil {
			return err
		}
		if dial == nil {
			logf("relay-only: the recipient is not told this machine's addresses; the relay still sees its IP")
		}
	}
	if dial != nil {
		if err := transport.EnableVia(dial); err != nil {
			return err
		}
		brokerClient = via.HTTPClient(dial)
		switch {
		case hops == nil:
			logf("relay-only via %s: the recipient is not told this machine's addresses, "+
				"and the relay and the broker see the proxy's", proxy)
		case proxy == nil:
			logf("relay-only through %s: the recipient is not told this machine's addresses, "+
				"the relay and the broker see the last hop's, and only the first hop sees this machine's", strings.Join(hops, ", "))
		default:
			logf("relay-only via %s, then through %s: the recipient is not told this machine's addresses, "+
				"the relay and the broker see the last hop's, and the first hop sees the proxy's", proxy, strings.Join(hops, ", "))
		}
		if len(hops) == 1 {
			logf("WARNING: a single hop sees both where this connection comes from and which relay it reaches; give two")
		}
	}

	lis, err := transport.Listen(transport.ListenOptions{
		Identity:       identity,
		Port:           uint16(*flagPort),
		AllowedClients: allowed,
		Verbose:        *flagVerbose,
		Logf:           logf,
	})
	if err != nil {
		return err
	}
	defer lis.Close()
	logf("relaying through %s", strings.Join(identity.RelayHosts(), ", "))

	secret, err := invite.NewSecret()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Closed once the whole manifest has been served. The session server
	// guarantees a single call, so no further guard is needed here.
	complete := make(chan struct{})
	srv, err := session.NewServer(session.ServerConfig{
		Listener:   lis,
		Secret:     secret,
		Manifest:   manifest,
		Sources:    sources,
		OutDir:     outDir,
		Lock:       !*flagNoLock && len(allowed) == 0,
		Logf:       logf,
		OnComplete: func() { close(complete) },
	})
	if err != nil {
		return err
	}

	// Publish the invitation only once the server is actually accepting.
	cleanup, err := publish(ctx, lis.Token(), secret, manifest, len(allowed) > 0, brokerClient, logf)
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}

	go func() {
		if err := srv.Serve(ctx); err != nil && ctx.Err() == nil {
			logf("serve: %v", err)
		}
	}()

	return waitAndDrain(ctx, cancel, lis, complete, logf)
}

// waitAndDrain blocks until an exit condition fires, then drains before
// returning. Every exit path goes through here.
func waitAndDrain(ctx context.Context, cancel context.CancelFunc, lis transport.Listener,
	complete <-chan struct{}, logf func(string, ...any)) error {

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigc)

	expire := time.NewTimer(*flagExpire)
	defer expire.Stop()

	select {
	case <-sigc:
		logf("interrupted; the invitation stops working now")
	case <-expire.C:
		logf("--expire reached after %v; the invitation stops working now", *flagExpire)
	case <-complete:
		if *flagOnce {
			logf("transfer complete")
			break
		}
		// The recipient may want a second copy, or a second file, so keep
		// serving. The invitation still dies at --expire either way.
		logf("transfer complete; still serving (pass --once to exit here)")
		select {
		case <-sigc:
			logf("interrupted; the invitation stops working now")
		case <-expire.C:
			logf("--expire reached after %v; the invitation stops working now", *flagExpire)
		}
	}

	// Drain before tearing anything down, so an in-flight transfer ends with
	// a clean EOF on the recipient's side rather than a hang.
	dctx, dcancel := context.WithTimeout(context.Background(), drainTimeout)
	defer dcancel()
	if err := lis.Drain(dctx); err != nil {
		logf("drain did not finish within %v: %v", drainTimeout, err)
	}
	cancel()
	return nil
}

// loadIdentity returns the server identity, ephemeral unless the operator
// explicitly asked for a saved one.
func loadIdentity() (*transport.Identity, error) {
	if *flagIdentity != "" {
		if !*flagIUnder {
			return nil, errors.New("--identity requires --i-understand-saved-keys: a saved key gives " +
				"every run the same address, so an invitation from a previous run still reaches this one")
		}
		if *flagRelay != "" {
			return nil, errors.New("--identity already pins a relay; drop --relay")
		}
		fmt.Fprintln(os.Stderr, "catdropd: WARNING: using a saved key. This address is reused across runs, "+
			"so anyone holding an older invitation can reach this process.")
		return transport.LoadIdentity(*flagIdentity)
	}
	if *flagRegion != "" {
		if *flagRelay != "" {
			return nil, errors.New("--relay and --relay-region are alternatives; give one")
		}
		b := []byte(*flagRegion)
		if path, ok := strings.CutPrefix(*flagRegion, "@"); ok {
			var err error
			if b, err = os.ReadFile(path); err != nil {
				return nil, fmt.Errorf("--relay-region: %w", err)
			}
		}
		return transport.NewIdentityFromRegionJSON(b)
	}
	if *flagRelay == "" {
		return nil, errors.New("--relay is required: catdrop needs your own DERP relay hostname " +
			"(see deploy/derper/README.md). Tailscale's public relays are logged and rate limited.")
	}
	return transport.NewIdentity(strings.Split(*flagRelay, ","))
}

func parseAllowed(s string) ([]transport.PeerKey, error) {
	if s == "" {
		return nil, nil
	}
	var out []transport.PeerKey
	for _, k := range strings.Split(s, ",") {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		pk := transport.PeerKey(k)
		if _, err := pk.Raw(); err != nil {
			return nil, fmt.Errorf("--allow: %w", err)
		}
		out = append(out, pk)
	}
	return out, nil
}

// publish seals the invitation and either posts it to the broker or prints it
// directly. It returns a cleanup func that cancels a brokered invitation.
//
// allowlisted says the server admits only keys given with --allow. hc, if
// non-nil, is the HTTP client for the broker.
func publish(ctx context.Context, token transport.Token, secret [wire.SecretSize]byte,
	m *wire.Manifest, allowlisted bool, hc *http.Client, logf func(string, ...any)) (func(), error) {

	hint := *flagHint
	if hint == "" && m.Mode == wire.ModeSend {
		hint = fmt.Sprintf("%d file(s), %s", len(m.Files), humanBytes(m.TotalSize))
	}
	payload := &invite.Payload{
		V:             invite.Version,
		Token:         string(token),
		SessionSecret: invite.EncodeSecret(secret),
		Port:          uint16(*flagPort),
		Hint:          hint,
		// Tells a recipient behind a proxy to present its persistent key,
		// the one --allow names, instead of one derived for this invitation.
		Allowlisted: allowlisted,
	}

	if *flagBroker == "" {
		direct, err := invite.EncodeDirect(payload)
		if err != nil {
			return nil, err
		}
		fmt.Println(direct)
		logf("hand that invitation to exactly one recipient: 'catdrop get <invitation>'")
		return nil, nil
	}

	key, err := invite.NewKey()
	if err != nil {
		return nil, err
	}
	sealed, err := invite.Seal(key, payload)
	if err != nil {
		return nil, err
	}
	b := &invite.Broker{BaseURL: *flagBroker, HTTPClient: hc}
	res, err := b.Put(ctx, sealed, *flagTTL, *flagMaxUses)
	if err != nil {
		return nil, err
	}
	link, err := invite.URL(*flagBroker, res.ID, key)
	if err != nil {
		return nil, err
	}
	fmt.Println(link)
	logf("the broker stores only ciphertext; the key after '#' never reaches it")

	id, del := res.ID, res.DeleteToken
	return func() {
		// Deleting the stored ciphertext stops anyone NEW from fetching the
		// invitation. It does not revoke the token for anyone who already
		// did -- only this process exiting does that, which is happening now.
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := b.Delete(cctx, id, del); err != nil {
			logf("could not cancel the stored invitation: %v", err)
		}
	}, nil
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
