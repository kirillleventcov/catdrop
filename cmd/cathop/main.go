// Command cathop is a catdrop hop. It extends connections to the other hops
// and relays its operator lists, so that someone reaching a relay through
// two of them is seen by neither hop together with that relay.
//
// It is meant to run next to a DERP relay, on the same machine. It forwards
// to nothing but what --allow lists, never to the open internet, so the
// traffic it carries cannot draw abuse complaints to its operator.
package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/kirillleventcov/catdrop/internal/hop"
)

var (
	flagListen  = flag.String("listen", fmt.Sprintf(":%d", hop.DefaultPort), "address to accept connections on")
	flagCert    = flag.String("cert", "", "TLS certificate chain for this hop's hostname, PEM (required); the one a DERP relay on this machine uses will do")
	flagKey     = flag.String("key", "", "private key for --cert, PEM (required)")
	flagAllow   = flag.String("allow", "", "comma-separated host[:port] list of the hops and relays this hop may extend to (required); the port defaults to 443")
	flagPrivate = flag.Bool("allow-private", false, "let the hop extend to loopback and private addresses, for testing on one machine; without it a listed name that resolves to one is refused")
	flagVerbose = flag.Bool("verbose", false, "log both neighbours of every connection; this writes the IP address of whoever connects")
)

func main() {
	flag.Usage = usage
	flag.Parse()

	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "cathop: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `cathop forwards catdrop connections to a listed set of hops and relays.

Usage:
  cathop --cert=<file> --key=<file> --allow=<host[:port]>,... [flags]

Flags:
`)
	flag.PrintDefaults()
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "cathop: "+format+"\n", args...)
}

func run() error {
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flag.Arg(0))
	}
	if *flagAllow == "" {
		return errors.New("--allow is required: a hop forwards only to the hops and relays it lists")
	}
	allow, err := hop.ParseList(*flagAllow)
	if err != nil {
		return fmt.Errorf("--allow: %w", err)
	}
	if *flagCert == "" || *flagKey == "" {
		return errors.New("--cert and --key are required")
	}
	cert, err := tls.LoadX509KeyPair(*flagCert, *flagKey)
	if err != nil {
		return err
	}
	if *flagVerbose {
		logf("WARNING: --verbose writes the IP address of everyone who connects. Do not keep this log.")
	}

	ln, err := net.Listen("tcp", *flagListen)
	if err != nil {
		return err
	}
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
	stopped := make(chan struct{})
	go func() {
		<-sigc
		close(stopped)
		ln.Close()
	}()

	logf("listening on %s; extending only to %s", ln.Addr(), strings.Join(allow, ", "))
	s := &hop.Server{
		TLSConfig:    &tls.Config{Certificates: []tls.Certificate{cert}},
		Allow:        allow,
		Log:          logEvent,
		AllowPrivate: *flagPrivate,
	}
	err = s.Serve(ln)
	select {
	case <-stopped:
		return nil
	default:
		return err
	}
}

// logEvent logs a connection. Without --verbose nothing names a machine
// beyond the hops and relays the operator listed.
func logEvent(e hop.Event) {
	switch {
	case *flagVerbose:
		logf("%s", e)
	case errors.Is(e.Err, hop.ErrNotAllowed):
		logf("refused a request for %q, which --allow does not list", e.Target)
	case e.Err != nil && e.Target != "":
		logf("could not reach %s: %v", e.Target, e.Err)
	}
}
