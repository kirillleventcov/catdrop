package transport

import (
	"errors"
	"sync"

	"tailscale.com/envknob"
)

// relayOnlyKnobs are the magicsock settings behind relay-only mode.
//
// TS_DEBUG_ALWAYS_USE_DERP swaps the UDP socket for one that drops every
// write and never reads, so there is no direct path, no STUN answer, and a
// zero local address from which no interface endpoint is derived. At the
// pinned versions that alone leaves the endpoint list empty, and tailcat
// sends no CallMeMaybe at all for an empty list (advertiseEndpoints returns
// early). TS_DEBUG_OMIT_LOCAL_ADDRS is the backstop: should magicsock start
// listing interface addresses despite the blocked socket, it still drops
// them.
//
// Both are debug knobs with no stability promise. What actually vouches for
// the property is the end-to-end test that reads every packet the relay
// forwards (TestRelayOnlyHidesAddresses in internal/e2e). Re-run it on every
// tailcat or tailscale.com bump.
var relayOnlyKnobs = []string{"TS_DEBUG_ALWAYS_USE_DERP", "TS_DEBUG_OMIT_LOCAL_ADDRS"}

var (
	modeMu    sync.Mutex
	relayOnly bool
	started   bool          // a Listen or NewClient has run in this process
	viaProxy  *connectProxy // set by EnableVia
)

// EnableRelayOnly makes every tunnel this process starts carry all traffic
// through the relay and never tell the peer any of this machine's addresses.
//
// It protects this side only: a peer that does not enable it still sends its
// own addresses, though nothing here will ever use them. The relay still sees
// this machine's IP, because the connection to it comes from there, unless
// EnableVia sends that connection through a proxy.
//
// It is process-wide and one-way, because the knobs underneath it are, and it
// must be called before the first Listen or NewClient. A tunnel already
// running would keep its real UDP socket and could still advertise what it
// learned, and a half-applied IP-hiding mode is worse than none, so a late
// call is an error rather than a partial switch.
func EnableRelayOnly() error {
	modeMu.Lock()
	defer modeMu.Unlock()
	if relayOnly {
		return nil
	}
	if started {
		return errors.New("transport: relay-only mode must be enabled before the first tunnel starts")
	}
	for _, k := range relayOnlyKnobs {
		// envknob.Setenv, not os.Setenv: magicsock registers these knobs at
		// init and only envknob.Setenv updates a registered value.
		envknob.Setenv(k, "true")
	}
	relayOnly = true
	return nil
}

// noteStarted records that a tunnel exists, which closes the window for
// EnableRelayOnly and EnableVia, and returns the proxy EnableVia set, if any.
func noteStarted() *connectProxy {
	modeMu.Lock()
	defer modeMu.Unlock()
	started = true
	return viaProxy
}
