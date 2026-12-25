//go:build !js

package transport

import (
	"context"
	"errors"
	"strings"
	"time"

	"tailscale.com/derp/derphttp"
	"tailscale.com/net/netmon"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

// CheckRelay connects to the identity's relay the way a tunnel does, proxy
// and certificate pin included, and leaves again. It returns why, if it
// cannot.
//
// tailcat does not say. It keeps trying a relay it cannot reach, quietly and
// for ever, so without this a sender behind a mistyped relay name hands out
// an invitation that looks like any other and that nobody can ever open.
//
// The connection is made with a key of its own, thrown away afterwards: with
// the identity's, the relay would take it and the tunnel's connection for one
// client seen twice, and drop packets while it made up its mind.
func (id *Identity) CheckRelay(ctx context.Context) error {
	reg := id.pk.Public.Region[0]
	if p := noteStarted(); p != nil {
		var err error
		if reg, err = viaRegion(p, reg, true); err != nil {
			return err
		}
	}
	// One failure may be a network still coming up. Three, or a relay that
	// has said nothing for this long, are an answer.
	const (
		attempts = 3
		patience = 15 * time.Second
	)
	start := time.Now()
	for n := 1; ; n++ {
		err := connectOnce(ctx, reg)
		if err == nil || ctx.Err() != nil {
			return err
		}
		if n == attempts || time.Since(start) > patience {
			return relayTrouble(err)
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func connectOnce(ctx context.Context, reg *tailcfg.DERPRegion) error {
	c := derphttp.NewRegionClient(key.NewNode(), logger.Discard, netmon.NewStatic(),
		func() *tailcfg.DERPRegion { return reg })
	defer c.Close()
	return c.Connect(ctx)
}

// relayTrouble puts what the DERP client says in words. It hands back text,
// not errors to test for, so this goes by the text.
func relayTrouble(err error) error {
	msg := err.Error()
	// "derphttp.Client.Connect connect to region 1 (): ..."
	if _, rest, ok := strings.Cut(msg, "): "); ok && strings.HasPrefix(msg, "derphttp.") {
		msg = rest
	}
	switch {
	case strings.Contains(msg, "GET failed"):
		// Followed by a page of whatever answered.
		return errors.New("something answers there, but it is not a relay")
	case strings.Contains(msg, "deadline exceeded"), strings.Contains(msg, "i/o timeout"):
		return errors.New("it does not answer")
	case strings.Contains(msg, "connection refused"), strings.Contains(msg, "actively refused"):
		return errors.New("nothing is listening there")
	case strings.Contains(msg, "no such host"):
		return errors.New("there is no server by that name")
	case strings.Contains(msg, "certificate signed by unknown authority"):
		return errors.New("its certificate is signed by an authority this machine does not trust. " +
			"If the relay is your own, give its certificate with --ca, or save it with 'catdrop config set ca <file>'")
	}
	return errors.New(msg)
}
