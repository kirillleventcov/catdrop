# A bare DERP relay

Every catdrop transfer meets at a DERP relay, and catdrop never uses
Tailscale's: those keep metadata logs, are rate limited, and access to them
can be withdrawn at any time. So the relay is a public node from a registry,
or one of your own.

The easier way to run your own is [`catnode`](../node/README.md), which is a
relay with STUN, a hop, a broker for short links, and optionally the browser
app, in one program. This directory is for when you want `derper` alone:
a relay and nothing else, so no short links and no hop.

## Provisioning

On a fresh Debian or Ubuntu VPS, with DNS already pointing at it:

```sh
sudo ./setup.sh derp.example.com you@example.com
```

That builds `derper` from the tailscale.com repository, installs a hardened
systemd unit, opens 443/tcp and 3478/udp, and starts it. The certificate is
obtained from Let's Encrypt by `derper` itself, which is why DNS has to
resolve first.

Then point catdrop at it, once:

```sh
catdrop config set relay derp.example.com
```

or per transfer with `catdrop send --relay=derp.example.com`. Only the sender
needs this; the invitation tells the recipient which relay to use.

## Minting a token pinned to it

`catdrop send` mints an ephemeral key pinned to your relay on every run, and
that is the normal path. The `tailcat` CLI is only needed
for a saved key, or to inspect a token. Install it at the same commit
`go.mod` pins, so what you inspect is what catdrop runs:

```sh
go install github.com/tailscale/tailcat/cmd/tailcat@v0.0.0-20260829042504-88929418b1a3
```

Then, on your own machine:

```sh
tailcat genkey --region=derp.example.com
```

Do **not** add `--fixed-region`. It is mutually exclusive with `--region` and
the command exits non-zero. `--fixed-region` means "probe for the nearest
region now and bake the result in", which only makes sense for the default
`--region=auto`. A hostname region is already baked into both the saved key and
the printed token, so restarts rendezvous in the same place and clients never
fetch a DERP map.

`genkey` writes a keyfile that
`catdrop send --identity=<file> --i-understand-saved-keys` reuses. Read the warning that flag prints before relying on it.

## Verify it

```sh
tailcat parse <token>
```

`Region[0].Nodes[0].HostName` must be your hostname, and there must be no
`RegionID` reference. A `RegionID` instead of a region means clients will go to
Tailscale to fetch a DERP map before they can connect.

Confirm from packet or DNS logs on a client that nothing resolves or contacts
`*.tailscale.com` during a transfer.

## Why `-verify-clients` is not set

That mode authenticates connecting clients against a local `tailscaled` socket
and a tailnet — exactly the control plane catdrop exists to avoid. Enabling it
would require every sender and recipient to already be on your tailnet.

The relay is therefore open to anyone who knows its hostname. That is the
intended design: it only ever forwards ciphertext it cannot read, it cannot
originate traffic, and it cannot address any peer that has not handed out a
token. What an open relay does cost you is bandwidth, so watch egress.

## Capacity

Every byte of a browser transfer, and of a private or relay-only one, crosses
the relay twice. A 1 Gbit/s VPS supports roughly 500 Mbit/s of such transfers
in aggregate at best, before overhead. Egress is the main recurring cost of
running a relay.

Transfers between two command-line peers usually hole punch and leave the
relay after the handshake, so they cost almost nothing.

## More than one relay

Give the sender the region as JSON, with several nodes in it, through
`catdrop send --relay-region=@region.json` (or `catdrop config set
relay-region region.json`); the invitation carries it to the recipient. Note tailcat issue #7:
client behaviour when a DERP map changes over time is not yet robust. Read that
issue and its resolution state before depending on failover between relays. A
single-relay deployment does not depend on it.
