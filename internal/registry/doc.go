// Package registry is catdrop's signed node list: how a client learns which
// public nodes exist without trusting whoever serves the list.
//
// A node is a machine one operator runs: a DERP relay, optionally a cathop
// forwarder beside it, optionally an invitation broker. A registry is a list
// of nodes signed with an ed25519 key. It is a static file that can be served
// from anywhere (a web host, a git repository's raw URL, a node); anyone can
// run one, and a client trusts a registry by holding its public key, not by
// trusting where the file comes from. This is deliberately much simpler than
// Tor's directory authorities: one maintainer, one key (or two while
// rotating), one file.
//
// # Format
//
// The document is JSON:
//
//	{
//	  "signed": "<base64url of the payload bytes>",
//	  "signatures": [
//	    {"key": "regkey:<base64url public key>", "sig": "<base64url signature>"}
//	  ]
//	}
//
// The payload is the JSON of a List. Each signature is ed25519 over
// "catdrop registry v1\n" followed by the payload bytes exactly as carried
// in "signed". Signing those bytes rather than a re-serialisation of the
// parsed list means there is no canonical form for two implementations to
// disagree on; the prefix keeps a registry signature from meaning anything
// in any other context. base64url is unpadded and strict throughout.
//
// Parsing is strict on both sides of the signature: unknown fields, trailing
// data, and a key repeated in one object (which encoding/json would resolve
// silently, matching case-insensitively) are refused, as is any list that
// breaks a rule in List.Validate. Host names are lower case and fully
// qualified, ports explicit or defaulted, brokers bare https origins, and
// every human-readable string printable UTF-8 with no control or bidi
// characters, because these strings are printed to terminals. A document is
// at most MaxDocSize bytes and a list at most MaxNodes nodes.
//
// Keys print as "regkey:..." (public) and "regpriv:..." (private seed). A
// client names a registry with one string, the URL with the trusted keys in
// the fragment: https://example.org/nodes.json#regkey:AbC... (see Ref).
//
// # Trust, rotation, rollback and expiry
//
// Verify accepts a document if at least one signature verifies under a key
// the client trusts, ignoring signatures by other keys. To rotate, a
// registry signs with both its old and its new key (Sign with two keys, or
// AddSignature), publishes the new key, and drops the old signature once
// its clients have moved. A client holding either key accepts the document
// throughout.
//
// Every list carries Issued and Expires. Verify refuses a list after its
// Expires (ErrExpired) and one issued more than MaxClockSkew in the future
// (ErrNotYetValid). Cache.Update also refuses a list issued earlier than the
// one it has cached (ErrRollback), even when the cached one has expired. A
// signature alone cannot stop whoever serves the file from serving an old,
// properly signed list instead of the current one; the rollback check stops
// that for any client that has seen the newer list, and Expires bounds it
// for a client that has not. A maintainer must therefore re-sign before
// Expires, and give every new list an Issued later than the last.
//
// # Choosing nodes
//
// PickRelay chooses a relay, at random among the admissible nodes, so that
// load spreads and no one operator sees every client. PickHops chooses a
// chain of hops run by operators distinct from each other and from the
// relay's, and fails with an error saying which rule could not be met rather
// than build a weaker chain. HopTargets gives a hop operator the allowlist
// the list implies. Probe measures TCP connect time to each relay.
//
// # What it does not protect against
//
// Whoever holds a registry key decides which nodes its clients use. A
// malicious or compromised registry can list only nodes it controls, or one
// operator under many names, and so steer clients through machines that see
// both ends of their connections, or list dead nodes to deny service. That
// costs metadata privacy and availability, never file contents, which stay
// end-to-end encrypted between sender and recipient whatever relay and hops
// carry them. Choose a registry the way you would choose a hop operator.
//
// "Distinct operators" means distinct Operator text, which the registry
// maintainer vouches for. Software cannot prove that two operators are
// different people, that their machines are on different networks, or that
// a node does not log. Country is self-declared in the same way.
//
// There is no bandwidth measurement, no load balancing beyond random choice,
// and no defence against one party joining under many identities; a
// registry's admission policy is the only defence.
package registry
