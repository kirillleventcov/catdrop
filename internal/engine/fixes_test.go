//go:build !js

package engine

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kirillleventcov/catdrop/internal/invite"
	"github.com/kirillleventcov/catdrop/internal/registry"
)

// TestPrivateRelayChoiceOnASmallNetwork: with too few operators for a chain
// of hops, a private sender still gets a relay. What it loses is said by
// pickHops; refusing to work at all would help nobody.
func TestPrivateRelayChoiceOnASmallNetwork(t *testing.T) {
	nodes := []registry.Node{
		{Name: "one", Operator: "A", Relay: "one.example", Hop: "one.example:8443", Broker: "https://one.example"},
		{Name: "two", Operator: "B", Relay: "two.example", Hop: "two.example:8443", Broker: "https://two.example"},
	}
	n := Network{Private: true, Registries: []string{"unused"}}
	for range 20 {
		node, err := n.chooseRelay(context.Background(), nodes, &route{relayOnly: true}, true)
		if err != nil {
			t.Fatalf("no relay from a two-node network: %v", err)
		}
		if node.Name != "one" && node.Name != "two" {
			t.Fatalf("chose %+v", node)
		}
	}

	var warned []string
	em := newEmitter(func(ev Event) {
		if ev.Level == "warn" {
			warned = append(warned, ev.Message)
		}
	})
	if hops := pickHops(nodes, &nodes[0], em); len(hops) != 0 {
		t.Errorf("hops %q from a network that has no two operators besides the relay's", hops)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "the relay will see this machine's IP address") {
		t.Errorf("going without hops was not warned of: %q", warned)
	}
}

// TestPrivateWithoutRegistriesWarns: private with nothing to choose hops from
// says what that leaves exposed, as a warning and not in passing.
func TestPrivateWithoutRegistriesWarns(t *testing.T) {
	for _, tc := range []struct {
		n    Network
		want bool
	}{
		{Network{Private: true}, true},
		{Network{Private: true, Registries: []string{"r"}}, false},
		{Network{Private: true, Hops: []string{"h.example"}}, false},
		{Network{Private: true, Via: "socks5://127.0.0.1:9050"}, false},
		{Network{}, false},
	} {
		warned := false
		tc.n.warnNoHops(newEmitter(func(ev Event) { warned = warned || ev.Level == "warn" }))
		if warned != tc.want {
			t.Errorf("%+v: warned %v, want %v", tc.n, warned, tc.want)
		}
	}
}

func TestMessage(t *testing.T) {
	err := fmt.Errorf("engine: no registry gave a list of nodes: %w", errors.New("registry: invalid node list: no nodes"))
	if got := Message(err); got != "no registry gave a list of nodes: invalid node list: no nodes" {
		t.Errorf("Message = %q", got)
	}
	// A word that merely ends like a package name is left alone.
	if got := Message(errors.New("the bishop: checkmate")); got != "the bishop: checkmate" {
		t.Errorf("Message = %q", got)
	}
	tlsErr := fmt.Errorf("dial: %w", x509.UnknownAuthorityError{})
	if got := Message(tlsErr); !strings.Contains(got, "--ca") {
		t.Errorf("a certificate nobody vouches for should point to --ca: %q", got)
	}
	wrapped := errors.New("the other side did not answer (transport: no response from server: context deadline exceeded)")
	if got := Message(wrapped); strings.Contains(got, "transport:") {
		t.Errorf("a package name survived inside brackets: %q", got)
	}
	if Message(nil) != "" {
		t.Error("Message(nil) is not empty")
	}
}

// TestBadInvitationsDoNotEchoSecrets: whatever is wrong with what was pasted,
// the answer does not repeat it. A link carries its key.
func TestBadInvitationsDoNotEchoSecrets(t *testing.T) {
	const key = "SECRETKEYSECRETKEYSECRETKEYSECRETKEYSECRETK"
	for _, text := range []string{
		"https://node.example/i/abc\x7f#" + key,
		"https://node.example/i/abc#" + key + "\n more",
		"https://[bad/i/abc#" + key,
		"catdrop1_" + key,
		"   ",
		key,
	} {
		_, _, err := resolve(context.Background(), text, nil, (*invite.Cache)(nil), newEmitter(nil))
		if err == nil {
			t.Errorf("%q was accepted", text)
			continue
		}
		if strings.Contains(err.Error(), key) {
			t.Errorf("the error for a bad invitation repeats it: %v", err)
		}
	}
}

// TestEndIsLast: nothing follows the end, whatever is still winding down.
func TestEndIsLast(t *testing.T) {
	var got []string
	em := newEmitter(func(ev Event) { got = append(got, ev.Event) })
	em.infof("before")
	em.end(ReasonComplete, nil)
	em.infof("after")
	em.emit(Event{Event: EvPeer, State: "gone"})
	em.end(ReasonError, errors.New("again"))
	if len(got) != 2 || got[0] != EvLog || got[1] != EvEnd {
		t.Errorf("events: %q, want one log and then the end", got)
	}
}

func TestErrorsCarryTheirKind(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errNoRelay, CodeSetup},
		{errIsDropBox, CodeDropBox},
		{errIsOffer, CodeOffer},
		{fmt.Errorf("opening it: %w", errIsDropBox), CodeDropBox},
		{errors.New("something else"), ""},
		{nil, ""},
	} {
		if got := CodeOf(tc.err); got != tc.want {
			t.Errorf("CodeOf(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	// Marking an error leaves errors.Is working on what it wraps.
	if !errors.Is(withCode(CodeUnreachable, context.DeadlineExceeded), context.DeadlineExceeded) {
		t.Error("a marked error hides the one inside it")
	}
}
