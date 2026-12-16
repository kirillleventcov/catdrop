package transport

import (
	"fmt"
	"net"
	"strconv"

	"github.com/tailscale/tailcat"
)

// RelayAddrs returns the relays a token rendezvouses at, each as host:port.
//
// A recipient that routes through hops needs this before it connects: a hop
// extends only to the relays its operator lists, and which hops will do
// depends on who runs the relay. Nothing is looked up or contacted; the
// answer is read out of the token.
func RelayAddrs(t Token) ([]string, error) {
	ci, err := tailcat.ParseConnBlob(tailcat.ConnBlob(t))
	if err != nil {
		return nil, fmt.Errorf("transport: parsing the token: %w", err)
	}
	var out []string
	for _, r := range ci.Region {
		for _, n := range r.Nodes {
			if n.STUNOnly || n.HostName == "" {
				continue
			}
			port := n.DERPPort
			if port == 0 {
				port = 443
			}
			out = append(out, net.JoinHostPort(n.HostName, strconv.Itoa(port)))
		}
	}
	if len(out) == 0 {
		// tailcat would fetch Tailscale's DERP map to find the relay. Every
		// token catdrop makes embeds its relay, so this one is not catdrop's.
		return nil, fmt.Errorf("transport: the token does not embed its relay")
	}
	return out, nil
}
