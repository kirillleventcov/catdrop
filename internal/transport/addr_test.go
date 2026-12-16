package transport

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
)

// TestAddrDerivationAssertionCatchesDrift checks the drift assertion: point the assertion at a deliberately wrong derivation and confirm it
// refuses rather than letting a token be published.
//
// This assertion is the whole safety net for the allowlist lock. If tailcat's
// address derivation changes and this does not fire, VerifyPeerKey silently
// starts giving wrong answers.
func TestAddrDerivationAssertionCatchesDrift(t *testing.T) {
	pub := key.NewNode().Public()

	if err := assertAddrDerivation(pub, addrForKey(pub)); err != nil {
		t.Fatalf("the correct derivation was rejected: %v", err)
	}

	// Flip one bit of the address tailcat supposedly assigned itself, which
	// is what a changed derivation would look like from in here.
	b := addrForKey(pub).As16()
	b[15] ^= 1
	wrong := netip.AddrFrom16(b)

	err := assertAddrDerivation(pub, wrong)
	if err == nil {
		t.Fatal("a changed derivation was accepted; catdrop send would publish a token it cannot enforce")
	}
	if !errors.Is(err, errAddrDerivationChanged) {
		t.Errorf("got %v, want errAddrDerivationChanged", err)
	}
	if !strings.Contains(err.Error(), "internal/transport/addr.go") {
		t.Errorf("the error should point at the file that needs fixing, got: %v", err)
	}
}

// TestAddrForKeyMatchesTailcatShape locks in the two properties the rest of
// the package depends on: the Tailscale ULA prefix, and a truncation to the
// first 10 key bytes.
func TestAddrForKeyMatchesTailcatShape(t *testing.T) {
	pub := key.NewNode().Public()
	a := addrForKey(pub).As16()
	raw := pub.Raw32()

	if got, want := a[:6], []byte{0xfd, 0x7a, 0x11, 0x5c, 0xa1, 0xe0}; string(got) != string(want) {
		t.Errorf("prefix = %x, want %x", got, want)
	}
	if string(a[6:]) != string(raw[:10]) {
		t.Errorf("address tail = %x, want the first 10 key bytes %x", a[6:], raw[:10])
	}
}

func TestPeerKeyRoundTrip(t *testing.T) {
	pub := key.NewNode().Public()
	pk := peerKeyOf(pub)

	raw, err := pk.Raw()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 32 {
		t.Fatalf("raw key is %d bytes, want 32", len(raw))
	}
	back, err := PeerKeyFromRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	if back != pk {
		t.Errorf("round trip changed the key: %q vs %q", back, pk)
	}

	if _, err := PeerKeyFromRaw(raw[:31]); err == nil {
		t.Error("a short raw key was accepted")
	}
	if _, err := PeerKey("").Raw(); !errors.Is(err, ErrNoPeerKey) {
		t.Error("an empty PeerKey should report ErrNoPeerKey")
	}
	if _, err := PeerKey("not-a-key").Raw(); err == nil {
		t.Error("a malformed PeerKey was accepted")
	}
}

// TestVerifyPeerKeyBinding covers what makes a peer's self-reported identity
// safe to act on: it must match the source address the transport delivered
// from, and must be rejected otherwise.
func TestVerifyPeerKeyBinding(t *testing.T) {
	mine := key.NewNode().Public()
	other := key.NewNode().Public()

	c := &tcConn{peer: peerIDForKey(mine)}

	if !c.VerifyPeerKey(peerKeyOf(mine)) {
		t.Error("the peer's own key did not verify against its own address")
	}
	if c.VerifyPeerKey(peerKeyOf(other)) {
		t.Error("a different peer's key verified; the allowlist could be pointed at anyone")
	}
	if c.VerifyPeerKey("") {
		t.Error("an empty key verified")
	}
	if c.VerifyPeerKey("garbage") {
		t.Error("a malformed key verified")
	}

	// A connection whose source address the transport could not supply must
	// never verify anything, rather than defaulting to trust.
	blind := &tcConn{}
	if blind.VerifyPeerKey(peerKeyOf(mine)) {
		t.Error("a connection with no known peer address verified a key")
	}
}

func TestNewIdentityRejectsNonHostnameRelay(t *testing.T) {
	// A bare word would be looked up as a region name in Tailscale's DERP
	// map, which is the network call this path exists to avoid.
	if _, err := NewIdentity([]string{"frankfurt"}); err == nil {
		t.Fatal("a bare region name was accepted as a relay")
	}
	if _, err := NewIdentity(nil); err == nil {
		t.Fatal("an empty relay list was accepted")
	}
	id, err := NewIdentity([]string{"derp.example.com"})
	if err != nil {
		t.Fatalf("a hostname relay was rejected: %v", err)
	}
	if got := id.RelayHosts(); len(got) != 1 || got[0] != "derp.example.com" {
		t.Errorf("RelayHosts = %v, want [derp.example.com]", got)
	}
}

// TestTokenEmbedsRelayHostname checks the token's relay pin in code rather
// than by eye with "tailcat parse".
//
// The token must carry the relay's hostname and no RegionID. A RegionID
// instead would send every client to Tailscale to fetch a DERP map before it
// could connect, which is the one thing a self-hosted relay exists to avoid,
// and it would fail silently -- transfers would still work.
func TestTokenEmbedsRelayHostname(t *testing.T) {
	const host = "derp.example.com"
	id, err := NewIdentity([]string{host})
	if err != nil {
		t.Fatal(err)
	}

	ci := id.pk.Public
	blob := ci.ConnBlob()

	parsed, err := tailcat.ParseConnBlob(blob)
	if err != nil {
		t.Fatalf("parsing the token we emit: %v", err)
	}
	if len(parsed.Region) != 1 {
		t.Fatalf("token carries %d regions, want exactly 1", len(parsed.Region))
	}
	if len(parsed.Region[0].Nodes) != 1 {
		t.Fatalf("token's region has %d nodes, want 1", len(parsed.Region[0].Nodes))
	}
	if got := parsed.Region[0].Nodes[0].HostName; got != host {
		t.Errorf("token's relay hostname = %q, want %q", got, host)
	}
	if parsed.RegionID != 0 {
		t.Errorf("token carries RegionID %d; clients would fetch a DERP map from Tailscale",
			parsed.RegionID)
	}
	if got := parsed.ServerPublic.NodePublic; got != id.pk.Private.Public() {
		t.Errorf("token's server key does not match the identity")
	}
}

// TestMultipleRelayHostnames confirms alternates land in one region rather
// than several, which is what tailcat expects.
func TestMultipleRelayHostnames(t *testing.T) {
	id, err := NewIdentity([]string{"a.example.com", " b.example.com ", ""})
	if err != nil {
		t.Fatal(err)
	}
	if got := id.RelayHosts(); len(got) != 2 || got[0] != "a.example.com" || got[1] != "b.example.com" {
		t.Errorf("RelayHosts = %v, want [a.example.com b.example.com]", got)
	}
	parsed, err := tailcat.ParseConnBlob(id.pk.Public.ConnBlob())
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Region) != 1 {
		t.Errorf("token carries %d regions, want 1", len(parsed.Region))
	}
}
