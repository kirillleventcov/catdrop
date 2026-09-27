package transport

import (
	"errors"
	"fmt"
	"net/netip"

	"tailscale.com/types/key"
)

// addrForKey is a local copy of tailcat's unexported tcAddrForKey.
//
// tailcat derives each node's tunnel address from its node key: Tailscale's
// ULA prefix fd7a:115c:a1e0::/48 followed by the FIRST 10 BYTES of the
// 32-byte key. That is an 80-bit truncation, so it is not reversible; it is
// only ever recomputed forwards and compared.
//
// Copying it is a liability, and a deliberate one: the derivation is
// unexported, and tailcat's README explicitly reserves the right to change or
// remove it. assertAddrDerivation below is the safety net, and it must run
// before a server ever publishes a token.
func addrForKey(k key.NodePublic) netip.Addr {
	var a [16]byte
	r := k.Raw32()
	a[0] = 0xfd
	a[1] = 0x7a
	a[2] = 0x11
	a[3] = 0x5c
	a[4] = 0xa1
	a[5] = 0xe0
	copy(a[6:], r[:10])
	return netip.AddrFrom16(a)
}

// errAddrDerivationChanged reports that tailcat's address derivation has moved
// out from under the copy above.
var errAddrDerivationChanged = errors.New(
	"tailcat's peer address derivation no longer matches transport.addrForKey; " +
		"do NOT publish a token until internal/transport/addr.go is fixed")

// assertAddrDerivation fails loudly if the local copy of the derivation
// disagrees with the address tailcat actually assigned to itself.
//
// This assertion is the whole safety net for the fragile part of the
// allowlist lock: if the derivation changed, VerifyPeerKey would start
// rejecting honest peers, or worse, accepting the wrong ones. Every server
// runs it between Start and printing a token.
func assertAddrDerivation(pub key.NodePublic, actual netip.Addr) error {
	if want := addrForKey(pub); want != actual {
		return fmt.Errorf("%w (computed %v, tailcat says %v)", errAddrDerivationChanged, want, actual)
	}
	return nil
}

// peerIDOf returns the PeerID for a tunnel address.
func peerIDOf(a netip.Addr) PeerID { return PeerID(a.String()) }

// peerIDForKey returns the PeerID a peer holding key k will connect from.
func peerIDForKey(k key.NodePublic) PeerID { return peerIDOf(addrForKey(k)) }

// nodeKeyOf parses a PeerKey back into a tailcat node key.
func nodeKeyOf(pk PeerKey) (key.NodePublic, error) {
	var k key.NodePublic
	if pk == "" {
		return k, ErrNoPeerKey
	}
	if err := k.UnmarshalText([]byte(pk)); err != nil {
		return k, fmt.Errorf("transport: malformed peer key: %w", err)
	}
	return k, nil
}

// peerKeyOf returns the PeerKey text form of a tailcat node key.
func peerKeyOf(k key.NodePublic) PeerKey { return PeerKey(k.String()) }

// rawOfPeerKey returns the 32 raw key bytes behind pk, for a HELLO frame.
func rawOfPeerKey(pk PeerKey) ([]byte, error) {
	k, err := nodeKeyOf(pk)
	if err != nil {
		return nil, err
	}
	r := k.Raw32()
	return r[:], nil
}

// peerKeyFromRaw parses the 32 raw key bytes from a HELLO frame.
func peerKeyFromRaw(b []byte) (PeerKey, error) {
	if len(b) != 32 {
		return "", fmt.Errorf("transport: peer key is %d bytes, want 32", len(b))
	}
	return peerKeyOf(key.NodePublicFromRaw32(memBytes(b))), nil
}
