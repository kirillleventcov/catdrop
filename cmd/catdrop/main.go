// Command catdrop is catdrop's command-line client. It opens an invitation and
// either downloads what is offered or uploads a file to a receiving sender.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/invite"
	"github.com/kirillleventcov/catdrop/internal/session"
	"github.com/kirillleventcov/catdrop/internal/transport"
	"github.com/kirillleventcov/catdrop/internal/via"
	"github.com/kirillleventcov/catdrop/internal/wire"
)

// dialTimeout bounds bringing the tunnel up. The handshake retries inside it,
// because early attempts are lost while the relay connection comes up.
const dialTimeout = 60 * time.Second

// invitationMaxAge is how long a fetched invitation is kept for reopening.
// It only works while its sender runs, which is usually far less than this.
const invitationMaxAge = 7 * 24 * time.Hour

var (
	flagOut       = flag.String("out", ".", "directory to write downloaded files into")
	flagIdentity  = flag.String("identity", defaultIdentityPath(), "path to this client's persistent identity; created on first use")
	flagEphemeral = flag.Bool("ephemeral", false, "use a throwaway identity instead of the persistent one, and keep no copy of a fetched invitation; a reconnect will then be refused by a sender that has locked its allowlist")
	flagVerbose   = flag.Bool("verbose", false, "enable tailcat's own logging; this writes peer public keys and IP addresses")
	flagYes       = flag.Bool("yes", false, "do not ask before downloading")
	flagRelayOnly = flag.Bool("relay-only", false, "send everything through the relay and never tell the sender this machine's IP addresses; the relay still sees them")
	flagVia       = flag.String("via", "", "reach the relay and the broker through this SOCKS5 proxy, e.g. socks5://127.0.0.1:9050 for Tor, so they see its address instead of this machine's; requires --relay-only")
	flagHops      = flag.String("hops", "", "reach the relay and the broker through these cathop hops in order, e.g. hop1.example,hop2.example (port 443 unless given), so that no one machine sees both this machine's address and the relay; requires --relay-only, and with --via the first hop is reached through the proxy")
)

func main() {
	flag.Usage = usage
	flag.Parse()

	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "catdrop: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `catdrop opens a catdrop invitation.

Usage:
  catdrop get <invitation>          download what the sender is offering
  catdrop put <invitation> <file>   upload a file to a receiving sender
  catdrop key                       print this client's public key

An <invitation> is either an https link (including everything after '#') or a
direct catdrop1_ invitation.

Flags:
`)
	flag.PrintDefaults()
}

func run() error {
	args := flag.Args()
	if len(args) == 0 {
		usage()
		return errors.New("no command given")
	}
	switch args[0] {
	case "get":
		if len(args) != 2 {
			return errors.New("usage: catdrop get <invitation>")
		}
		return cmdGet(args[1])
	case "put":
		if len(args) != 3 {
			return errors.New("usage: catdrop put <invitation> <file>")
		}
		return cmdPut(args[1], args[2])
	case "key":
		return cmdKey()
	default:
		usage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "catdrop: "+format+"\n", args...)
}

// cmdKey prints the client's stable public key, which a sender puts in
// --allow to bind an invitation to this client in advance.
func cmdKey() error {
	id, err := loadOrCreateIdentity()
	if err != nil {
		return err
	}
	fmt.Println(id.PeerKey())
	logf("give this to a sender so they can run: catdropd --allow=<key> ...")
	return nil
}

func cmdGet(link string) error {
	hc, err := setupNetwork()
	if err != nil {
		return err
	}
	p, done, err := resolve(link, hc, invitationCache())
	if err != nil {
		return err
	}
	if p.Hint != "" {
		logf("the sender describes this as: %s", session.Printable(p.Hint))
	}

	ctx, stop := interruptible()
	defer stop()

	sc, closeAll, err := connect(ctx, p)
	if err != nil {
		return err
	}
	defer closeAll()

	m, err := sc.Manifest()
	if err != nil {
		return err
	}
	if m.Mode != wire.ModeSend {
		return errors.New("this invitation is for uploading; use 'catdrop put'")
	}
	if len(m.Files) == 0 {
		return errors.New("the sender is offering no files")
	}

	fmt.Fprintf(os.Stderr, "\nOffered: %d file(s), %s total\n", len(m.Files), humanBytes(m.TotalSize))
	for i := range m.Files {
		fmt.Fprintf(os.Stderr, "  %s  (%s)\n", session.Printable(m.Files[i].Name), humanBytes(m.Files[i].Size))
	}
	fmt.Fprintln(os.Stderr)
	if !*flagYes && !confirm(ctx, "Download into "+*flagOut+"?") {
		return errors.New("cancelled")
	}

	pr := newProgress()
	sc.SetProgress(pr.report)

	for i := range m.Files {
		path, err := sc.Download(ctx, m, i, *flagOut)
		if err != nil {
			pr.clear()
			if errors.Is(err, context.Canceled) {
				return errors.New("interrupted; what arrived is kept, and running the same command " +
					"again resumes it while the sender is still running")
			}
			return err
		}
		pr.clear()
		fmt.Fprintf(os.Stderr, "  saved %s\n", session.Printable(path))
	}
	done()
	logf("done")
	return nil
}

func cmdPut(link, path string) error {
	hc, err := setupNetwork()
	if err != nil {
		return err
	}
	p, done, err := resolve(link, hc, invitationCache())
	if err != nil {
		return err
	}

	ctx, stop := interruptible()
	defer stop()

	sc, closeAll, err := connect(ctx, p)
	if err != nil {
		return err
	}
	defer closeAll()

	m, err := sc.Manifest()
	if err != nil {
		return err
	}
	if m.Mode != wire.ModeReceive {
		return errors.New("this invitation is offering files; use 'catdrop get'")
	}

	pr := newProgress()
	sc.SetProgress(pr.report)
	if err := sc.Upload(ctx, path); err != nil {
		pr.clear()
		if errors.Is(err, context.Canceled) {
			return errors.New("interrupted; the receiver discards a partial upload")
		}
		return err
	}
	pr.clear()
	done()
	logf("uploaded %s", filepath.Base(path))
	return nil
}

// interruptible returns a context that Ctrl-C or SIGTERM cancels, so a
// transfer can stop cleanly and keep what it has.
//
// The first signal is all it catches. Once it has fired, the default
// behaviour is restored, so a second Ctrl-C ends the process at once should
// anything still be stuck.
func interruptible() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, func() { stop() })
	return ctx, stop
}

// invitationCache returns where fetched invitations are kept for reopening,
// or nil to keep none.
func invitationCache() *invite.Cache {
	if *flagEphemeral {
		// A throwaway identity cannot reconnect to a sender that locked to
		// it anyway, and the point of the flag is to leave nothing behind.
		return nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil
	}
	c := &invite.Cache{Dir: filepath.Join(dir, "catdrop", "invitations")}
	c.Prune(invitationMaxAge)
	return c
}

// setupNetwork applies --relay-only, --via and --hops, which must happen
// before anything touches the network, and returns the HTTP client for the
// broker (nil for the default one).
func setupNetwork() (*http.Client, error) {
	for _, f := range []struct{ name, val string }{{"--via", *flagVia}, {"--hops", *flagHops}} {
		if f.val != "" && !*flagRelayOnly {
			return nil, fmt.Errorf("%s requires --relay-only: without it the sender is told this machine's addresses, "+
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
			return nil, err
		}
		dial = proxy.DialContext
	}
	var hops []string
	if *flagHops != "" {
		var err error
		if hops, err = hop.ParseList(*flagHops); err != nil {
			return nil, fmt.Errorf("--hops: %w", err)
		}
		c := &hop.Chain{Hops: hops, Dial: dial}
		dial = c.DialContext
	}
	if *flagRelayOnly {
		if err := transport.EnableRelayOnly(); err != nil {
			return nil, err
		}
		if dial == nil {
			logf("relay-only: the sender is not told this machine's addresses; the relay still sees its IP")
		}
	}
	if dial == nil {
		return nil, nil
	}
	if err := transport.EnableVia(dial); err != nil {
		return nil, err
	}
	switch {
	case hops == nil:
		logf("relay-only via %s: the sender is not told this machine's addresses, "+
			"and the relay and the broker see the proxy's", proxy)
	case proxy == nil:
		logf("relay-only through %s: the sender is not told this machine's addresses, "+
			"the relay and the broker see the last hop's, and only the first hop sees this machine's", strings.Join(hops, ", "))
	default:
		logf("relay-only via %s, then through %s: the sender is not told this machine's addresses, "+
			"the relay and the broker see the last hop's, and the first hop sees the proxy's", proxy, strings.Join(hops, ", "))
	}
	if len(hops) == 1 {
		logf("WARNING: a single hop sees both where this connection comes from and which relay it reaches; give two")
	}
	return via.HTTPClient(dial), nil
}

// resolve turns an invitation string into its payload, fetching and
// decrypting it from the broker when the invitation is a link. hc, if
// non-nil, is the HTTP client for the broker.
//
// A link's sealed invitation is kept in cache, if non-nil, and reopened from
// there next time. Fetching consumes a use, and a single-use link has none
// left after the first, so without the copy an interrupted transfer could
// never be resumed with the link it came from. done drops the copy; call it
// once the transfer has finished.
func resolve(link string, hc *http.Client, cache *invite.Cache) (p *invite.Payload, done func(), err error) {
	link = strings.TrimSpace(link)
	if invite.IsDirect(link) {
		p, err := invite.DecodeDirect(link)
		return p, func() {}, err
	}
	base, id, key, err := invite.ParseURL(link)
	if err != nil {
		return nil, nil, err
	}
	done = func() { cache.Forget(base, id) }

	if sealed, ok := cache.Load(base, id); ok {
		if p, err := invite.Open(key, sealed); err == nil {
			logf("reopening this invitation from the copy kept when it was first opened")
			return p, done, nil
		}
		// A copy this link's key does not open belongs to no link the user
		// has: drop it and ask the broker.
		cache.Forget(base, id)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	b := &invite.Broker{BaseURL: base, HTTPClient: hc}
	// Fetching consumes a use. If the sender set max-uses to 1, the stored
	// copy is gone after this, which stops anyone else from opening the link
	// but does NOT stop us from reconnecting: the token is already in hand.
	c, left, err := b.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	p, err = invite.Open(key, c)
	if err != nil {
		return nil, nil, err
	}
	kept := false
	if cache != nil {
		if err := cache.Store(base, id, c); err != nil {
			logf("could not keep a copy of this invitation (%v), so this link will not reopen it", err)
		} else {
			kept = true
		}
	}
	if left <= 0 {
		if kept {
			logf("this link is now used up at the broker; the same command still reopens it " +
				"on this machine until the transfer completes")
		} else {
			logf("this invitation has now been consumed and cannot be opened again")
		}
	}
	return p, done, nil
}

// connect brings up the tunnel and completes the session handshake.
func connect(ctx context.Context, p *invite.Payload) (*session.Client, func(), error) {
	secret, err := invite.DecodeSecret(p.SessionSecret)
	if err != nil {
		return nil, nil, err
	}

	var id *transport.ClientIdentity
	if !*flagEphemeral {
		if id, err = loadOrCreateIdentity(); err != nil {
			return nil, nil, err
		}
	}
	// Behind a proxy or hops the relay no longer sees this machine's address,
	// but it would still see the same key in every session. So present one
	// derived for this invitation, unless the sender admits only the
	// persistent key.
	if id != nil && (*flagVia != "" || *flagHops != "") {
		if p.Allowlisted {
			logf("the sender bound this invitation to this client's own key (catdropd --allow), " +
				"so the relay can tell this session has the same recipient as others that use it")
		} else if id, err = id.ForInvitation(transport.Token(p.Token), secret[:]); err != nil {
			return nil, nil, err
		}
	}

	if *flagVerbose {
		logf("WARNING: --verbose writes peer public keys and IP addresses to stderr")
	}

	cl, err := transport.NewClient(transport.ClientOptions{
		Token:    transport.Token(p.Token),
		Identity: id,
		Verbose:  *flagVerbose,
		Logf:     logf,
	})
	if err != nil {
		return nil, nil, err
	}

	logf("connecting...")
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := cl.Dial(dctx, p.Port)
	if err != nil {
		cl.Close()
		return nil, nil, err
	}

	// The key the tunnel actually uses, ephemeral or not: without it in HELLO
	// the sender cannot lock its transport to this client, and anyone else
	// holding the invitation could still complete a handshake.
	sc, err := session.NewClient(session.ClientConfig{
		Conn:    conn,
		Secret:  secret,
		PeerKey: cl.PeerKey(),
		Logf:    logf,
	})
	if err != nil {
		conn.Close()
		cl.Close()
		return nil, nil, err
	}
	return sc, func() { sc.Close(); cl.Close() }, nil
}

// loadOrCreateIdentity returns this client's persistent identity, creating it
// on first use.
//
// Persistence matters beyond convenience: once a sender has locked its
// allowlist to this client, a reconnect must present the same key or it is
// dropped silently at the handshake. That is what makes resume work across a
// dropped connection.
func loadOrCreateIdentity() (*transport.ClientIdentity, error) {
	path := *flagIdentity
	if path == "" {
		return transport.NewClientIdentity(), nil
	}
	b, err := os.ReadFile(path)
	if err == nil {
		id := &transport.ClientIdentity{}
		if err := id.UnmarshalText([]byte(strings.TrimSpace(string(b)))); err != nil {
			return nil, fmt.Errorf("parsing identity %s: %w", path, err)
		}
		return id, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading identity: %w", err)
	}

	id := transport.NewClientIdentity()
	text, err := id.MarshalText()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, append(text, '\n'), 0o600); err != nil {
		return nil, fmt.Errorf("writing identity: %w", err)
	}
	logf("created a new client identity at %s", path)
	return id, nil
}

func defaultIdentityPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "catdrop", "client.key")
}

// confirm asks a yes/no question, and answers no if ctx ends first: a read
// from the terminal cannot be interrupted, so it would otherwise swallow
// Ctrl-C until Enter was pressed.
func confirm(ctx context.Context, prompt string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", prompt)
	answers := make(chan string, 1)
	go func() {
		var answer string
		fmt.Scanln(&answer)
		answers <- answer
	}()
	select {
	case answer := <-answers:
		answer = strings.ToLower(strings.TrimSpace(answer))
		return answer == "y" || answer == "yes"
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr)
		return false
	}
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
