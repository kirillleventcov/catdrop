//go:build js

package transport

import (
	"errors"

	"tailscale.com/tailcfg"
)

// The browser reaches its relay over a WebSocket that the page opens, which
// a proxy set here could not redirect, so there is no via mode in it. The
// real one lives in via.go; leaving it out keeps its dependencies out of the
// wasm binary, where they would be dead weight.

type connectProxy struct{}

// EnableVia always fails in the browser.
func EnableVia(DialFunc) error {
	return errors.New("transport: routing through a proxy is not available in the browser")
}

// viaRegion and viaToken are only called once EnableVia has succeeded.

func viaRegion(*connectProxy, *tailcfg.DERPRegion, bool) (*tailcfg.DERPRegion, error) {
	panic("unreachable")
}

func viaToken(*connectProxy, Token) (Token, error) { panic("unreachable") }

func (*connectProxy) announce(string) {}
