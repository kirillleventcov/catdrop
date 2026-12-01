<p align="center"><em>"OnionShare speed, on tailcat's data plane, with a relay you own."</em></p>

# catdrop

catdrop sends a file to one specific person. The file is encrypted end to
end with WireGuard®, it never touches cloud storage, and nobody in the middle
ever holds a copy. One side offers a file and gets an invitation; the other
side opens the invitation, on the command line or in a browser, and the file
flows straight between the two of you.

It has the operational shape of [OnionShare](https://onionshare.org/) but runs
on [tailcat](https://github.com/tailscale/tailcat)'s data plane instead of
Tor, so it is fast enough to actually send a large file with. tailcat gives
you point-to-point WireGuard tunnels with NAT hole punching and a DERP relay as
the fallback path; catdrop adds one-shot invitations, a file protocol with
resume, a lock that binds each invitation to a single recipient, and a browser
client so the person you are sending to needs nothing installed.

You don't need a Tailscale account, and you don't need root: it's a userspace
program that doesn't touch your routing tables or DNS. You do need a DERP relay
of your own ([see below](#bring-your-own-derp-relay)). That part is not
optional, and the reasons are worth reading.

```sh
$ catdropd --relay=derp.example.com report.pdf
catdropd: offering 1 file(s), 4.2 MiB total
catdropd: relaying through derp.example.com
catdrop1_XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX
catdropd: hand that invitation to exactly one recipient: 'catdrop get <invitation>'
```

```sh
$ catdrop get 'catdrop1_XXXXXXXX...'
catdrop: the sender describes this as: 1 file(s), 4.2 MiB
catdrop: connecting...

Offered: 1 file(s), 4.2 MiB total
  report.pdf  (4.2 MiB)

Download into .? [y/N] y
  saved report.pdf
catdrop: done
```

## Install

There are no prebuilt binaries yet. Build from source with Go 1.26.10 or later;
tailcat is fetched from the module proxy at the commit `go.mod` pins, and
nothing else is needed:

```sh
$ go install github.com/kirillleventcov/catdrop/cmd/catdropd@latest
$ go install github.com/kirillleventcov/catdrop/cmd/catdrop@latest
```

Or from a checkout:

```sh
$ git clone https://github.com/kirillleventcov/catdrop
$ cd catdrop
$ go build ./cmd/catdropd && go build ./cmd/catdrop
```

Two binaries come out. `catdropd` is the sender: it offers files (or accepts
them) and prints an invitation. `catdrop` is the recipient's command-line
client. A recipient can also skip the install entirely and open the invitation
in a browser, if you host the [web app](#short-links-and-the-browser).

## Usage

### Send a file

```sh
$ catdropd --relay=derp.example.com report.pdf
catdropd: offering 1 file(s), 4.2 MiB total
catdropd: relaying through derp.example.com
catdrop1_XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX
catdropd: hand that invitation to exactly one recipient: 'catdrop get <invitation>'
(hangs, waiting...)
```

The `catdrop1_...` line is the invitation. It carries everything a recipient
needs: the tunnel address, the session secret, and a short hint about what is
on offer. Hand it to exactly one person over a channel you trust.

Several files are fine (`catdropd --relay=... a.pdf b.zip c.mov`). The sender
keeps running until the transfer completes and `--once` is set, until
`--expire` fires (30 minutes by default), or until you press Ctrl-C. Whichever
comes first, the invitation dies with the process.

### Receive it

```sh
$ catdrop get 'catdrop1_XXXXXXXX...'
catdrop: the sender describes this as: 1 file(s), 4.2 MiB
catdrop: created a new client identity at /home/you/.config/catdrop/client.key
catdrop: connecting...

Offered: 1 file(s), 4.2 MiB total
  report.pdf  (4.2 MiB)

Download into .? [y/N] y
  saved report.pdf
catdrop: done
```

`--out=<dir>` chooses where files land, and `--yes` skips the prompt. The
client identity it created on first run is what lets it resume a download
after a dropped connection; more on that [below](#keys-and-identities).

### Receive files instead

Run the sender in receive mode to get a drop box: whoever holds the invitation
can put files in, and nothing else.

```sh
$ catdropd --relay=derp.example.com --receive=./incoming
catdropd: relaying through derp.example.com
catdrop1_XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX
```

And the other side:

```sh
$ catdrop put 'catdrop1_XXXXXXXX...' holiday-photos.zip
catdrop: connecting...
catdrop: uploaded holiday-photos.zip
```

In the browser the same invitation shows a file picker instead of a download
button.

### Lock it to one person

By default the first client to present the session secret is pinned, and
every later WireGuard handshake from anyone else is dropped without a reply:
not a rejection, not a RST, silence. Anyone who gets a forwarded copy of the
invitation after that can't even confirm a server is there.

If you already know who you are sending to, you can close the window before
first contact as well. The recipient prints their public key once:

```sh
$ catdrop key
nodekey:cfb6bfa77a0654d7450947fd6acef17d2cd848da1d30b2540b13dac272ddfd16
catdrop: give this to a sender so they can run: catdropd --allow=<key> ...
```

and the sender allows only that key from the very first handshake:

```sh
$ catdropd --relay=derp.example.com --allow=nodekey:cfb6bf...ddfd16 report.pdf
```

`--no-lock` turns the first-contact pin off, for when you really do want to
serve several people from one invitation.

A key printed in advance is the same in every session, so with `--allow` a
relay can tell that sessions share a recipient even when `--via` or `--hops`
hides where they come from (see [Keys and identities](#keys-and-identities)).

### Short links and the browser

A direct invitation is long and has no expiry. If you host the two Cloudflare
Workers in this repo (an invitation broker and the web app, [deploy notes
below](#hosting-the-web-app)), `catdropd` can post a *sealed* invitation to
the broker and print a short link instead:

```sh
$ catdropd --relay=derp.example.com --broker=https://catdrop.example report.pdf
catdropd: offering 1 file(s), 4.2 MiB total
catdropd: relaying through derp.example.com
https://catdrop.example/i/xK3nQ2vB7pLm#8fJqR4tWzY1cN6hK
catdropd: the broker stores only ciphertext; the key after '#' never reaches it
```

The recipient opens that in a browser, or runs `catdrop get` with it. The
broker never sees the key after `#` (browsers don't send URL fragments to
servers), so it holds a blob it cannot open, and the link is single-use
(`--max-uses`) and expires (`--ttl`, one hour by default). A direct invitation
works in the browser too, as `https://catdrop.example/#catdrop1_...`.

> [!WARNING]
> **A used link is not a revoked link.** Opening an invitation deletes it from
> the broker, so nobody else can open it. It does *not* take away access from
> whoever already opened it; they hold a working token from that moment on.
> The transfer stops working when `catdropd` exits, and nothing else ends it.
> That is why `--expire` always applies and why ephemeral keys are the default:
> process exit is the only real revocation there is.

### Resume

Interrupted downloads pick up where they left off. `catdrop` writes a `.part`
file plus a small sidecar recording which chunks are verified, and on reconnect
asks the sender only for what is missing. Every chunk the sidecar claims is
re-hashed against the manifest before it is trusted, so the file on disk is
always the authority; losing the sidecar, say to a `kill -9`, costs a rehash
of the `.part` file, not the chunks already in it.

Ctrl-C stops a download straight away, even one stuck on a stalled relay, and
keeps what has arrived. A second Ctrl-C ends the process outright. To resume,
run the same `catdrop get` command again.

That works with a short link too, although opening it spends its one use at
the broker. `catdrop` keeps the sealed invitation it fetched in your cache
directory (`$XDG_CACHE_HOME/catdrop/invitations` on Linux), still encrypted
under the key in the link, and reopens it from there. The copy is deleted when
the transfer completes, and after a week regardless; `--ephemeral` keeps none.

Resume works within one sender session, not across sender restarts: with
ephemeral keys the token dies with the sender, so a `.part` file can outlive
the invitation that would let you finish it.

The browser resumes within the open tab. On a dropped connection it offers to
reconnect and fetches just the missing chunks, but it has no `.part` file to
come back to after a reload.

### Try it on one machine

No VPS, hostname or certificate needed. `scripts/local-relay.sh` builds the
pinned `derper`, mints a self-signed certificate, starts a relay on
`127.0.0.1:3340`, and writes a region file that pins the certificate by hash.

Terminal 1, the relay:

```sh
$ scripts/local-relay.sh
```

Terminal 2, the sender:

```sh
$ go build ./cmd/catdropd && go build ./cmd/catdrop
$ ./catdropd --relay-region=@.local-relay/region.json --once ./some-file
```

Terminal 3, the recipient:

```sh
$ ./catdrop --out=/tmp/received get '<the catdrop1_... line catdropd printed>'
$ cmp ./some-file /tmp/received/some-file
```

Worth trying from there: kill `catdrop` mid-transfer and run it again to see
resume; run a second `catdrop` with `--ephemeral` after the first has
connected to see it time out silently; run `catdropd --receive=./incoming` and
`catdrop put`; and pass `--verbose` on either side to watch the relay and any
direct path being negotiated.

## Bring your own DERP relay

Every catdrop session bootstraps through a DERP relay, and browser recipients
never leave it, because a browser cannot hole punch. tailcat's public relays
are logged, rate limited, and revocable, so catdrop refuses to use them: it
insists on a relay hostname of yours.

Running one takes a VPS with a hostname. `derper` gets its own TLS certificate
from Let's Encrypt:

```sh
$ sudo deploy/derper/setup.sh derp.example.com you@example.com
```

That installs the pinned `derper`, a systemd unit, and the firewall rules; see
[deploy/derper/README.md](deploy/derper/README.md) for what it does and how
to check it is working. Then every invitation embeds the hostname, so
recipients need no flags and never contact Tailscale for anything.

For several relays in one region (a `derper` mesh), or the local test relay,
pass the region as JSON with `--relay-region=@file` instead of `--relay`.

## Run a hop

`--hops` reaches the relay through a chain of `cathop` forwarders instead of
directly, so that no one machine sees both your address and the relay you
use:

```sh
$ catdropd --relay=derp.example.com --relay-only --hops=hop1.example,hop2.example report.pdf
```

`catdropd` opens TLS to `hop1.example` and asks it to extend to
`hop2.example`. Inside that it opens TLS to `hop2.example` and asks it to
extend to the relay, and the relay connection runs inside both. Each hop
decrypts only its own layer: the first sees your address and the name of the
second, the second sees the first and the relay, and the relay sees the second
hop. Each hop resolves the next name itself. The recipient picks hops of its
own with `catdrop --hops`, and the two chains meet only at the relay.

A hop is `cathop` (`go install github.com/kirillleventcov/catdrop/cmd/cathop@latest`),
which extends connections only to the hops and relays its operator lists,
never to anything else:

```sh
$ cathop --cert=/etc/ssl/hop1.example.crt --key=/etc/ssl/hop1.example.key \
    --allow=hop2.example,derp.example.com,catdrop.example
```

It needs a certificate for its own hostname that clients trust, like any
HTTPS server. It is meant to run next to a DERP relay, and the relay's
certificate will do, but `derper` holds port 443, so a hop beside it listens
on another port (`--listen=:8443`), and clients give that port
(`--hops=hop1.example:8443,...`). A hop in the middle of a chain has to list
the next hop; a last hop has to list the relay, and the broker too if its
users open links. By default it logs nothing that names a client;
`--verbose` logs both neighbours of every connection.

## Keys and identities

**The sender's key is ephemeral by default.** Each `catdropd` run generates a
fresh WireGuard key in memory and prints an invitation nobody has ever seen.
When the process exits the key is gone and the invitation is dead forever.
Reusing a saved key from `tailcat genkey --region=<relay-hostname>` is
possible with `--identity=<file>`, but anyone who ever held an invitation for
that key can reach every future session on it, so the flag also demands
`--i-understand-saved-keys`.

**The recipient's identity is persistent by default.** `catdrop` creates a
client key at `$XDG_CONFIG_HOME/catdrop/client.key` on first run, and the
browser client keeps one in `localStorage`. This is not just convenience: once
a sender has locked its allowlist to you, a reconnect presenting a different
key is dropped silently at the handshake. A recipient that regenerated its key
could never resume, which is exactly when resuming matters. `--ephemeral` uses
a throwaway key anyway, and breaks resume.

**With `--via` or `--hops`, `catdrop` presents a key derived for each
invitation.** A
relay sees every client's key, so one persistent key would let it tell that
sessions for different invitations share a recipient, whatever address they
come from. The derived key comes from the persistent one and the invitation,
so it is the same on every reconnect and resume still works. The exception is
an invitation the sender bound to your printed key with `--allow`: that key is
the only one it admits, so `catdrop` presents it and says so.

**The invitation is a bearer capability.** It contains the session secret, so
whoever holds it can connect until the sender locks. Share it the way you
would share a password.

## What this protects, and what it does not

Read this before you rely on catdrop, and before you describe it to anyone
else.

**Protected against:**

- **Cloud storage providers.** Nobody reads, retains, scans or loses your file,
  because nobody else ever has it. There is no copy at rest anywhere.
- **Passive network observers.** All payload traffic is WireGuard-encrypted end
  to end. The relay forwards ciphertext it cannot read.
- **The relay operator**, including you when the relay is yours.
- **Anyone who reads the broker's storage.** The broker holds a blob encrypted
  under a key that only ever travels in a URL fragment. Holding the stored
  ciphertext is not enough to open it.
- **The recipient learning your IP address, if you pass `--relay-only`.** On
  `catdropd` it sends every byte through the relay and never tells the
  recipient any of your addresses; on `catdrop` it does the same for a
  recipient. It hides you from the peer, not from the relay (see
  [Known limits](#known-limits)).
- **The relay and the broker learning your IP address, if you also pass
  `--via`.** `--via=socks5://127.0.0.1:9050` sends the connection to the relay
  and every request to the broker through a SOCKS5 proxy such as Tor, and
  lets the proxy resolve their hostnames. They see the proxy's address
  instead of yours. It requires `--relay-only`.
- **The relay and the broker learning your IP address, and any one hop
  learning both your address and your relay, if you pass `--hops`.** The
  relay and the broker see your last hop, and each hop sees only the machine
  before it and the one after it (see [Run a hop](#run-a-hop)). It requires
  `--relay-only`. With `--via` as well, the proxy reaches your first hop,
  which then sees the proxy instead of you.

**Not protected against:**

- **The recipient learning the sender's IP address, without `--relay-only`.**
  By default the sender advertises its public and local addresses to every
  peer, unprompted. A browser recipient cannot act on those addresses but still
  receives them, so a browser recipient does **not** mean "IP hidden"; only the
  sender's `--relay-only` does. Anyone you send an invitation to can run a
  client that reads them.
- **Anyone learning that two addresses exchanged data.** With the CLI on both
  ends, neither side passing `--relay-only`, and successful hole punching, each
  side learns the other's public IP. That is the protocol working as intended.
- **The relay operator correlating endpoints.** A relay sees source addresses,
  destination public keys, byte counts and timing. If you run it, you are that
  observer, and so is whoever can compel or compromise your VPS provider.
  `--relay-only` does not change this; it hands the relay every byte.
  `--via` and `--hops` swap your address for the proxy's or the last hop's
  and give a recipient a different key for each invitation, but an invitation
  bound with `--allow` still carries the recipient's one printed key, and the
  relay can link the sessions that use it.
- **A recipient who forwards the invitation.** Locking to the first client
  mitigates this; it does not eliminate it.
- **Traffic analysis.** No padding, no cover traffic, no fixed-rate
  transmission. File sizes and transfer timing are visible to the relay. With
  `--hops`, anyone who sees both sides' first hops can match a sender to a
  recipient by byte counts and timing alone.
- **A state-level adversary.** If that is your threat model, the correct tool
  is OnionShare over Tor, and catdrop is the wrong answer.

## How it works

```
                 ┌──────────────────────────────┐
                 │  broker (Cloudflare Worker)  │
                 │  stores only sealed blobs    │
                 └──────────────┬───────────────┘
        POST sealed invite      │      GET sealed invite
                 ┌──────────────┴───────────────┐
                 │                              │
        ┌────────┴──────────┐          ┌────────┴─────────┐
        │ catdropd (sender) │          │ catdrop / browser│
        └────────┬──────────┘          └────────┬─────────┘
                 │                              │
                 │      ┌────────────────┐      │
                 └──────┤ derper (yours) ├──────┘
                   DERP │  TLS hostname  │ DERP
                        └────────────────┘
                 │                              │
                 └───── direct UDP if both ─────┘
                        sides are native
```

1. **The sender starts.** `catdropd` builds a manifest of the files (names,
   sizes, per-chunk BLAKE3 hashes), generates an ephemeral WireGuard key
   pinned to your relay, and starts a tailcat listener. The tailcat address
   plus a fresh session secret become the invitation.

2. **The invitation travels out of band.** Either you hand the `catdrop1_`
   string over yourself, or `catdropd` seals it under a random key, posts the
   ciphertext to the broker, and prints a link with the key in the fragment.
   The broker is on the path for delivering the invitation only. It never
   sees file data, and by construction it cannot read what it stores.

3. **The recipient dials.** `catdrop` (or the wasm client in the browser)
   connects to the same relay and completes the WireGuard handshake through
   it. Native peers then run tailcat's NAT traversal and usually upgrade to a
   direct UDP path; browsers stay on the relay.

4. **HELLO, then lock.** Inside the tunnel the client sends the session secret
   and its own public key. The sender verifies the key against the
   connection's source address, and then, unless `--no-lock`, tells the
   transport to allow only that key from now on. Everyone else is dropped at
   the handshake.

5. **Transfer.** A small framed binary protocol runs inside the tunnel: the
   client fetches the manifest, then requests chunk ranges, verifying each
   chunk's hash as it lands. Receive mode runs the same protocol the other
   way.

Three mechanisms bind an invitation to one recipient, strongest first:
`--allow` (silence for everyone else from the first packet), the
lock-after-first-contact default (silence for everyone else after the first
client), and the session secret alone (the fallback when a peer has no stable
identity; the content stays protected, the server's existence does not).
Between `catdropd` starting and the first client connecting, anyone holding
the invitation can complete a handshake and confirm a server is there. Locking
closes that window on first contact; it does not close it retroactively.

## Hosting the web app

The recipient-side web app and the broker are two Cloudflare Workers that must
share an origin. An invitation link is `<base>/i/<id>#<key>`, and both the
page and `catdrop` derive the broker's API (`<base>/api/i/<id>`) from that
same base. Deploy the broker first, from `worker/`, then the web app from
`web/worker/`; [worker/README.md](worker/README.md) and
[web/README.md](web/README.md) have the exact commands. Then point senders at
the page's origin with `--broker=https://catdrop.example`.

The browser client is tailcat compiled to WebAssembly, 25.5 MiB uncompressed
and 5.1 MiB over the wire. That is over Cloudflare Pages' per-file cap, so it
is served from R2 with per-request `Content-Encoding` negotiation. It is
cached after the first load.

Without the Workers, everything still works: `catdropd` prints a direct
invitation, which carries the same capability and simply has no expiry and no
burn-on-read.

## Command reference

### `catdropd`

```
catdropd --relay=<host> [flags] <file>...
catdropd --relay=<host> --receive=<dir> [flags]
```

| Flag | Default | Meaning |
|------|---------|---------|
| `--relay` | | Your relay's hostname. Required unless `--relay-region` or `--identity` is given. |
| `--relay-region` | | A DERP region as JSON, or `@file`. For several relays in one region, or the local test relay. |
| `--port` | `8080` | TCP port served inside the tunnel. |
| `--expire` | `30m` | Exit after this long. The invitation dies with the process. |
| `--once` | `false` | Exit as soon as the transfer completes. |
| `--receive` | | Accept files into this directory instead of sending. |
| `--allow` | | Recipient public keys to allow from the very first handshake. |
| `--no-lock` | `false` | Do not bind the invitation to the first client. |
| `--hint` | derived | Short description shown before the recipient connects. |
| `--broker` | | Broker base URL. Without it, a direct invitation is printed. |
| `--ttl` | `1h` | How long the broker keeps the invitation. |
| `--max-uses` | `1` | How many times it may be fetched from the broker. |
| `--relay-only` | `false` | Send everything through the relay and never tell the recipient your IP addresses. The relay still sees them. |
| `--via` | | Reach the relay and the broker through a SOCKS5 proxy, e.g. `socks5://127.0.0.1:9050` for Tor, so they see its address instead of yours. Requires `--relay-only`. |
| `--hops` | | Reach the relay and the broker through these `cathop` hops in order, e.g. `hop1.example,hop2.example` (port 443 unless given). Requires `--relay-only`; with `--via`, the proxy reaches the first hop. |
| `--verbose` | `false` | Enable tailcat's logging. **Writes peer keys and IP addresses.** |
| `--identity` | | Reuse a saved key from `tailcat genkey`. Requires `--i-understand-saved-keys`. |

### `catdrop`

```
catdrop get <invitation>          download what the sender is offering
catdrop put <invitation> <file>   upload to a sender in receive mode
catdrop key                       print this client's public key
```

| Flag | Default | Meaning |
|------|---------|---------|
| `--out` | `.` | Directory to write downloads into. |
| `--identity` | `$XDG_CONFIG_HOME/catdrop/client.key` | This client's persistent identity. |
| `--ephemeral` | `false` | Use a throwaway identity, and keep no copy of a fetched invitation. Breaks resume. |
| `--yes` | `false` | Do not ask before downloading. |
| `--relay-only` | `false` | Send everything through the relay and never tell the sender your IP addresses. The relay still sees them. |
| `--via` | | Reach the relay and the broker through a SOCKS5 proxy, e.g. `socks5://127.0.0.1:9050` for Tor, so they see its address instead of yours. Requires `--relay-only`. |
| `--hops` | | Reach the relay and the broker through these `cathop` hops in order, e.g. `hop1.example,hop2.example` (port 443 unless given). Requires `--relay-only`; with `--via`, the proxy reaches the first hop. |
| `--verbose` | `false` | Enable tailcat's logging. |

### `cathop`

```
cathop --cert=<file> --key=<file> --allow=<host[:port]>,... [flags]
```

| Flag | Default | Meaning |
|------|---------|---------|
| `--cert` | | TLS certificate chain for the hop's hostname, PEM. Required. |
| `--key` | | Private key for `--cert`, PEM. Required. |
| `--allow` | | The hops and relays, and the broker, that the hop may extend to, as `host[:port]` (port 443 unless given). Required. |
| `--listen` | `:443` | Address to accept connections on. |
| `--verbose` | `false` | Log both neighbours of every connection. **Writes clients' IP addresses.** |

## Hacking on it

```
.
  internal/transport/   the ONLY package importing tailcat
  internal/wire/        framing and manifest
  internal/dropfs/      manifests, .part files, resume state
  internal/session/     the request/response conversation
  internal/invite/      sealed invitations and the broker client
  internal/via/         the SOCKS5 proxy behind --via
  internal/hop/         the hop chain behind --hops, and cathop's forwarding
  internal/e2e/         end-to-end tests over a real tunnel
  cmd/catdropd/         sender daemon
  cmd/catdrop/          command-line client
  cmd/cathop/           hop forwarder
  cmd/catdropwasmbuild/ builds the browser client
  wasm/                 browser client entrypoint
  web/                  browser app, and the Worker that serves it
  worker/               the invitation broker
  deploy/derper/        relay provisioning
  scripts/              local test relay
  testdata/             wire-format vectors shared by Go and TypeScript
```

`internal/transport` is the only package that imports tailcat, whose README
says its Go API, CLI flags, output format and wire format may all change. A
breaking upstream change should touch one directory. tailcat itself is not in
this tree; it is pinned by commit in `go.mod` and read from the module cache:

```sh
$ go list -m -f '{{.Dir}}' github.com/tailscale/tailcat
```

The implementation was verified against tailcat commit `8892941`
(2026-08-29) and `tailscale.com` at `246c82a` (2026-07-20). Re-check the
assumptions recorded in that package's comments on every bump.

### Tests

```sh
$ go test ./...                        # includes end-to-end over a real relay
$ cd worker && bun test                # broker
$ cd web && bun test && bun run typecheck
$ cd web/worker && bunx wrangler deploy --dry-run --outdir /tmp/catdrop-web   # asset and binding check
```

The end-to-end tests start a real DERP relay in-process and run actual
transfers through a real tunnel: manifest, chunked transfer, resume, receive
mode, the allowlist lock, and the drain-on-exit behaviour. Relay-only mode is
checked by a tap between the peers and the relay that reads every packet
delivered, together with a control run showing the same tap does catch the
addresses sent in the default mode. `--via` is checked by the same tap with a
relay whose hostname only a stand-in SOCKS proxy can resolve: the test fails
on any connection to the relay that the proxy did not make, and on any lookup
of that name by the local resolver. Its control run shows both are caught
without `--via`. `--hops` is checked by running a transfer with two
in-process hops per side, sender and recipient in separate processes: every
hop's log, and the relay's, must show connections from and to its two
neighbours only, told apart by IP and port, and each side's resolver must be
asked for its first hop and nothing else.
`testdata/wire-vectors.json` is checked by both the Go implementation and the
TypeScript mirror, so the two cannot drift apart silently.

### The broker, locally

```sh
$ cd worker
$ echo 'RATE_LIMIT_SALT=local-dev-salt' > .dev.vars      # gitignored
$ bunx wrangler d1 execute catdrop --file=./schema.sql --local
$ bunx wrangler dev --port 8787
```

Then `catdropd --broker=http://127.0.0.1:8787 ...` prints a link instead of a
direct invitation, `catdrop get '<link>'` fetches and opens it, and fetching
it a second time is a 404.

### The browser, locally

Not exercised by the automated tests; this is the manual path.

1. Start the local relay as above, then open `https://127.0.0.1:3340` in the
   browser once and accept the self-signed certificate. The browser reaches
   the relay over WebSockets and does its own TLS, so the hash pin in the
   region file means nothing to it.
2. `cd web && bun install && bun run build` to build the wasm and the bundle.
3. Run the broker as above, and in another terminal
   `cd web/worker && bunx wrangler dev --port 8788`. Concurrent `wrangler dev`
   sessions resolve service bindings to each other, so `/api/*` on 8788
   reaches the broker.
4. `catdropd --relay-region=@.local-relay/region.json --broker=http://127.0.0.1:8788 ./some-file`
   and open the printed link.

## Known limits

- **Browser transfers are relay-only**, so throughput is bounded by your
  relay, not by the two endpoints' links. Every byte crosses it twice.
- **Firefox and Safari cannot stream downloads to disk.** There the browser
  client holds the file in memory and caps transfers at 512 MiB. Use `catdrop`
  or a Chromium-based browser for anything larger.
- **The browser cannot send.** Offering files means running `catdropd`; the
  wasm client only ever dials out. Browser-to-browser is not a thing.
- **`catdropd`'s peer map is never pruned.** Until the allowlist locks, anyone
  with the invitation can repeatedly handshake under fresh keys and grow it.
  `--expire` bounds the damage; nothing else does.
- **One stream per connection.** No pipelining and no multiplexing, because
  the browser client is single-stream by construction.
- **A client that exits pauses briefly.** The whole TCP stack runs in the
  client process too, and tearing it down the instant a stream closes can
  discard the final ACK, leaving the sender to wait out its drain timeout.
  `catdrop` and the browser client keep the engine up for a quarter of a
  second after the last close.
- **`--relay-only` hides your IP from the peer, not from the relay.** Your
  connection to the relay comes from your real address, as in every session.
  It also covers only the side that passes it: a peer without it still
  advertises its own addresses, though a relay-only side never uses them. And
  every byte crosses the relay twice, so throughput is the relay's, as for
  browser transfers.
- **`--relay-only` rests on two debug settings of Tailscale's networking
  stack**, `TS_DEBUG_ALWAYS_USE_DERP` and `TS_DEBUG_OMIT_LOCAL_ADDRS`, which
  carry no stability promise. What vouches for it is an end-to-end test that
  reads every packet the relay delivers and fails on any address a peer is
  sent. Re-run `go test ./internal/e2e` on every tailcat or `tailscale.com`
  bump.
- **`--via` hides your IP from the relay and the broker, nothing more.** The
  proxy sees which relay and broker you use, when, and how much you send,
  though not what. Tailscale's network checks probe the relay directly over
  STUN and ICMP, which cannot cross a proxy, so `--via` aims those probes at
  127.0.0.1. What vouches for that is the `--via` end-to-end test (see
  [Tests](#tests)); re-run it on every bump as well.
- **`--hops` takes a list you write by hand.** There is no public list of
  hops yet. Nothing checks that your hops are run by different people on
  different networks, and nothing can prove that a hop does not log; two hops
  with one operator, or a first hop and a relay with one operator, see both
  ends. The first hop sees your address, and the last hop must list the
  broker for a link to open through it.
- **`cathop` reads its certificate once**, at start. Restart it after the
  certificate is renewed.
- **Without `--via` or `--hops`, the relay connection follows
  `HTTPS_PROXY`**, as the broker requests always have. That is not a
  substitute for either: it honours `NO_PROXY` and skips relays on loopback
  addresses, so it can fall back to connecting directly without telling you.

## Stability

catdrop is young and tracks tailcat, which promises no API, CLI or wire-format
stability of its own. Invitations, the framing inside the tunnel, and the
flags may all change between commits until there is a tagged release. Pin a
commit if you depend on it.

## License

BSD-3-Clause, matching tailcat. See [LICENSE](LICENSE).
