# catdrop

catdrop sends files from your computer straight to another person's,
encrypted end to end over a WireGuard® tunnel, with no copy stored anywhere in
between. You run `catdrop send`, hand over the link it prints, and the other
person opens it with `catdrop get` or in a browser.

```sh
$ catdrop send report.pdf
· offering 1 file, 4.2 MB
· meeting the other side at node.example.org (public node node-example-org)

https://node.example.org/i/gL13Zuj-JucFAO9CCrgb7w#jHMXzbLtsVF5XPikM3JwO9OJvPKEf3iRgq2F5hvayeI

  Give that to exactly one person. They open it in a browser, or run
    catdrop get '<link>'
  It works until 18:36 (30 minutes from now), or until you press Ctrl-C.

· this invitation now belongs to the first person to open it; anyone else who tries it is turned away
· recipient 84ae18 connected
✓ recipient 84ae18 has everything
✓ done; the invitation has stopped working
```

On the other machine:

```sh
$ catdrop get 'https://node.example.org/i/gL13Zuj-JucFAO9CCrgb7w#jHMXzbLtsVF5XPikM3JwO9OJvPKEf3iRgq2F5hvayeI'
· this link is used up now, but this machine can open it again until the transfer completes
· the sender describes this as: 1 file, 4.2 MB

  report.pdf     4.2 MB

Save 1 file, 4.2 MB, to /home/you/Downloads? [y/N] y
✓ report.pdf
✓ done: 1 file, 4.2 MB, in /home/you/Downloads
```

The two machines find each other through a *relay*, a server that passes
encrypted traffic between them without being able to read it. When the two
can reach each other directly, the file then goes directly; when they cannot,
it keeps going through the relay. Either way the relay only ever sees
ciphertext.

There are three ways to use it, and they all speak to each other: the
command, [the app](#the-app) (`catdrop ui`, the same program in a window), and
[the browser](#receiving), where a recipient needs nothing installed.

catdrop is built on [tailcat](https://github.com/tailscale/tailcat),
which provides the tunnels; you need no Tailscale account and no root.

**The state of the network.** catdrop is designed to run on public *nodes*
(relays that volunteers run for others) listed in signed *registries*. The
software for that exists and is in this repository. The network itself does
not exist yet: there is no official registry and no public node. Until someone
runs them, you use catdrop with a relay of your own, or try it on one machine.
[First use](#first-use) shows all three.

## Install

There are no prebuilt binaries yet. You need Go 1.26.10 or later; nothing
else, and no C compiler.

```sh
$ go install github.com/kirillleventcov/catdrop/cmd/catdrop@latest
```

Or from a checkout, which also builds `catnode` (the server, see
[Running a node](#running-a-node)) and `cathop` (a stand-alone hop):

```sh
$ git clone https://github.com/kirillleventcov/catdrop
$ cd catdrop
$ make build
```

The programs land in `bin/`. `make install` puts the same three programs in
`$GOBIN`. `make dist` builds release archives for macOS, Linux and Windows on
amd64 and arm64 into `dist/`, with a `SHA256SUMS` file.

A build can carry a default registry, used when the person running it has
added none, so that a distribution which runs a network can ship a `catdrop`
that works with nothing configured:

```sh
$ make build REGISTRY='https://nodes.example.org/nodes.json#regkey:...'
```

When someone using such a build adds a registry of their own, the built-in
one is saved in their settings beside it, where `catdrop nodes remove` can
take it away.

## First use

With nothing configured, `catdrop send` stops and tells you what it needs:

```sh
$ catdrop send report.pdf
✗ there is no relay to use. Add a registry of public nodes with 'catdrop nodes add <url>', or name a
  relay of your own with 'catdrop config set relay <hostname>'
```

You have three ways forward.

**Add a registry.** If someone you trust runs a registry, they give you its
address, which ends in the key that signs it. catdrop fetches and checks the
list before saving it:

```sh
$ catdrop nodes add 'https://nodes.example.org/nodes.json#regkey:sp9cNX0428TDaU5NiHWyTURJFkw4LijTZYQ-gpS0dmw'
✓ added https://nodes.example.org/nodes.json, which lists 3 nodes
```

From then on `catdrop send` picks a nearby node by itself. Only the sender
needs this; a recipient learns the relay from the invitation.

**Use a relay of your own.** Run [`catnode`](#running-a-node) on a small
server with a DNS name, then tell catdrop about it once:

```sh
$ catdrop config set relay node.example.org
$ catdrop config set broker https://node.example.org
```

The second line gives you short links; without it you get a long
`catdrop1_...` invitation instead. A plain `derper` relay works too
([deploy/derper](deploy/derper/README.md)), without short links.

**Try it on one machine.** No server, hostname or certificate needed:

```sh
$ make dev-node
```

That runs `catnode --dev`: a relay, a hop and a broker on 127.0.0.1 with a
self-signed certificate. It prints the settings to save, with paths for your
machine:

```
  Or save the three settings once, and leave the flags off from then on:
    catdrop config set relay-region /home/you/.local/state/catnode/dev/region.json
    catdrop config set broker https://127.0.0.1:3340
    catdrop config set ca /home/you/.local/state/catnode/dev/dev-cert.pem
```

Run those, then `catdrop send` in a second terminal and `catdrop get` in a
third. The recipient needs only the `ca` setting (or `--ca=<file>` on the
command line), because the certificate is self-signed. To open a link in a
browser, visit `https://127.0.0.1:3340` once and accept the certificate, and
start the node with `--web-dir=web/public` after building the app
(`make web`).

## Sending

```sh
$ catdrop send report.pdf
```

By default an invitation is for one person. The first person to open it is
the only one it will ever serve; anyone else who tries it, even with a copy of
the link, gets no answer. `catdrop send` keeps running until that person's
catdrop reports that it has everything, verified, then exits, and the
invitation stops working the moment it does. It also stops after 30 minutes
(`--expire`) or when you press Ctrl-C. If it expires before everyone it was
for has finished, it says so and exits with status 1.

The line on standard output is the *invitation*: a short link, or with no
broker a long `catdrop1_...` string. It is the only thing the other person
needs. Treat it like a password until it has been used; whoever holds it
first gets the file.

**Several people.** `--to=3` serves the first three people to open it, and
exits once all three have finished:

```sh
$ catdrop send --to=3 photos
· offering 2 files, 2.1 MB
· meeting the other side at node.example.org (public node node-example-org)

https://node.example.org/i/_UFZt5NMcBW4ZrD68B48KQ#qsRThDuaED96_6ngAffLWn7p0j0XivJRYiSYwJ7xK9w

  Give that to up to 3 people. They open it in a browser, or run
    catdrop get '<link>'
  It works until 18:36 (30 minutes from now), or until you press Ctrl-C.
```

**Anyone.** `--anyone` serves whoever holds the invitation, with no limit,
until `--expire` or Ctrl-C. It is then as public as wherever you post it. The
invitation is not stored at the broker; the whole of it travels in the part of
the link after `#`:

```sh
$ catdrop send --anyone --expire=6h talk.mp4
· offering 1 file, 4.2 MB
· meeting the other side at node.example.org (public node node-example-org)

https://node.example.org/#catdrop1_eyJ2IjoxLCJ0b2tlbiI6InRjb21Gd1dDRHpLVTc3YW5fVlVBNGRKT1pGa...

  Give that to whoever you like: anyone who has it can use it. They open it in a browser, or run
    catdrop get '<link>'
  It works until 00:06 on Sat 26 Dec (6 hours from now), or until you press Ctrl-C.
```

**Folders.** Name a folder and it is sent whole, keeping its structure.
Symbolic links and anything else that is not a regular file are left out,
and catdrop says so. `--pick` chooses files in the system's file dialog
instead. `--copy` also puts the invitation on the clipboard, and `--qr` draws
the link as a QR code, to open it on a phone.

**Named recipients.** If you know who you are sending to, the recipient runs
`catdrop key` once and gives you the result:

```sh
$ catdrop key
nodekey:22cd488db2ece6b1c27a331fc9f31b25608f698ce27feb9d532401e42af6ac1d
· give this to a sender so they can run: catdrop send --allow=<key> ...
```

With `--allow=<key>,...` the invitation admits only those keys, from the very
first packet; to anyone else the sender does not seem to exist. Its short link
can be opened as many times as the broker allows, so a stranger who gets hold
of it cannot use it up before the real recipient does.

**Receiving files instead.** `catdrop inbox` turns it round: it prints an
invitation that lets the holder put files into a folder of yours, and nothing
else. Like `send`, it is for one person unless you pass `--to=N` or
`--anyone`, and it stays open until that many people have finished uploading
(with `--anyone`, until `--expire` or Ctrl-C):

```sh
$ catdrop inbox --to=2 ~/incoming
· meeting the other side at node.example.org (public node node-example-org)

https://node.example.org/i/fBVY0KY6cB4IyHP6trWf4g#oGH6YmocPCPM4znX8JmWSQ3c3MhavgzpjEvN3p7cmsE

  Give that to up to 2 people. They open it in a browser, or run
    catdrop put '<link>' <files>
  It works until 18:37 (30 minutes from now), or until you press Ctrl-C.
```

Each visitor uploads files or folders with `catdrop put`, or picks them in the
browser:

```sh
$ catdrop put 'https://node.example.org/i/fBVY0KY6cB4IyHP6trWf4g#oGH6YmocPCPM4znX8JmWSQ3c3MhavgzpjEvN3p7cmsE' photos report.pdf
· this link is used up now, but this machine can open it again until the transfer completes
✓ photos/2026/dog.jpg
✓ photos/beach.jpg
✓ report.pdf
✓ done: 3 files uploaded
```

and the inbox reports each file as it arrives:

```
· 84ae18 connected
✓ /home/you/incoming/photos/2026/dog.jpg  900 kB
✓ /home/you/incoming/photos/beach.jpg  1.2 MB
✓ /home/you/incoming/report.pdf  4.2 MB
✓ 84ae18 has finished uploading
· this invitation now belongs to the first 2 people to open it; anyone else who tries it is turned away
· fce1a0 connected
✓ /home/you/incoming/report (2).pdf  4.2 MB
✓ fce1a0 has finished uploading
✓ done: received 4 files, 10.5 MB. The invitation has stopped working
```

A file whose name is already taken is saved under a new one, as `report
(2).pdf` was here. A file whose upload was cut short is discarded, and a
visitor who disconnects before saying it has finished does not count as
finished. A folder named on the `put` command line may be a symbolic link to
one; links inside it are left out.

**Other choices.** `--keep` serves on after everyone has finished, until
`--expire`. `--hint` sets the short description the recipient sees before
connecting (by default, the file count and size). `--node=<name>` picks a
particular public node instead of a nearby one; `catdrop nodes` lists their
names.

## Receiving

```sh
$ catdrop get '<link or catdrop1_... invitation>' [folder]
```

Quote the invitation: a link contains characters your shell would otherwise
interpret, and the part after `#` is the key. catdrop shows what is on offer
and asks before downloading; `--yes` skips the question. The folder defaults
to the `download-dir` setting, or the current directory. `catdrop receive` and
`catdrop open` are the same command.

The first time, catdrop creates a client identity (a key pair) in its
settings folder. It is what lets you resume: a sender that has admitted you
recognises the same key when you reconnect.

**When the connection drops**, catdrop says so, makes it again by itself and
goes on from where it was. Slowness is never taken for a lost connection,
however bad it gets: only 45 seconds in which nothing at all arrives are.
After three tries that get nowhere, or one if it was the sender who hung up,
it gives up and keeps what has arrived. So a sender's laptop may sleep for
about two minutes without anybody having to do anything.

**Resuming.** Ctrl-C stops a download straight away and keeps what has
arrived; a second Ctrl-C ends the process outright. Run the same command
again to continue:

```sh
$ catdrop get --yes '<link>'
· reopening this invitation from the copy kept when it was first opened
· the sender describes this as: 1 file, 400 MB

  big.bin     400 MB

· resuming "big.bin": 377 MB of 400 MB already on disk
✓ big.bin
✓ done: 1 file, 400 MB, in /home/you/Downloads
```

While a file is incomplete it is kept as `big.bin.part`, beside a small
`big.bin.catdropstate` file recording which chunks are verified. On resume
every chunk the state file claims is hashed again before it is trusted, so
the data on disk is always the authority. A link can be opened only so many
times at the broker, so catdrop keeps the sealed copy it fetched in your cache
folder, still encrypted under the key in the link, and reopens it from there.
The copy is deleted when the transfer completes, and after a week regardless.
`--ephemeral` keeps no copy and uses a throwaway identity, so it cannot
resume.

An invitation dies with the `catdrop send` that printed it. If the sender
has stopped, ask them to send the same files again and open the new
invitation into the same folder: catdrop finds the `.part` file and fetches
only what is missing.

catdrop will not write a download through a symbolic link sitting where its
`.part` file would go.

**In a browser.** If the node that made the link also serves the browser app,
the recipient opens the link and downloads with nothing installed. A node
that does not serve it answers the link with a short page explaining how to
open it with `catdrop get`.

The page says what is on offer before anything moves, and saves straight into
the folder you choose in Chrome and Edge. Firefox and Safari cannot do that:
there it arrives as an ordinary download, several files as one `.zip`. It
makes a dropped connection again by itself, and a transfer you stop goes on
from where it was. A browser has no `.part` file to come back to, though, so a
reload starts the transfer again. If the invitation is to an inbox, you choose
files or folders, or drop them on the page. See [Known limits](#known-limits)
for what a browser cannot do.

## The app

```sh
$ catdrop ui
✓ opened in your browser. If it did not appear, open:
  http://127.0.0.1:60317/#k=...
  Ctrl-C quits
```

`catdrop ui` is the same program with a window: it opens a page in your
browser, served from your own machine, with three tabs.

- **Send.** Add files and folders with the system's file dialog, say who the
  invitation is for (one person, a number of people, or anyone who has it) and
  how long it lasts, and create it. The invitation appears as a ticket: the
  link or code to copy, a QR code to open it on a phone, one slot for each
  person it admits that fills as they connect and finish, and the time it has
  left. "Stop sharing" ends it at once. Under "More options" are a note for the
  recipient and `--allow`'s list of the only people to admit.
- **Receive.** Paste an invitation. You see what is offered, and the sender's
  own description of it, before anything is downloaded, and choose where to
  save it. A dropped connection is made again by itself, and a download you
  stop keeps what arrived; "Resume download" goes on with it. If the invitation
  turns out to be to an inbox, the same screen asks which files to put in it.
- **Inbox.** Choose a folder, hand out the invitation, and watch files
  arrive.

Settings holds what `catdrop config` holds: the lists of public nodes you
trust, a relay of your own, the download folder, whether transfers are private
unless you say otherwise, and this computer's public key. With nothing
configured, the first screen says what is missing and takes you there.

The page is the only thing the app serves, and only to you. It listens on
`127.0.0.1` on a port chosen at start, and every request must carry a secret
made for that run, which is in the address the browser is opened with. A web
page you visit cannot reach it, and neither can another machine. Each transfer
is a separate `catdrop` process, started by the app, so an invitation stops
working the moment you stop it or quit.

The app quits on Ctrl-C, or by itself two minutes after its page is closed if
nothing is being sent or received (`--idle-exit` changes that; `0` never
does). `--no-open` prints the address instead of opening a browser, and
`--no-dialogs` asks for typed paths instead of showing file dialogs, for a
machine without a desktop. Nothing else needs building: the page is inside the
`catdrop` binary.

## Private transfers

```sh
$ catdrop send --private report.pdf
$ catdrop get --private '<link>'
```

By default catdrop is fast. Each side tells the other its network addresses
so they can try a direct connection, and each connects to the relay from its
own address. `--private` changes both, at the cost of speed:

1. **Everything goes through the relay**, and the other side is never told
   this machine's addresses.
2. **The relay is reached through two hops.** A *hop* is a forwarder on a
   public node. catdrop opens an encrypted connection to the first hop, asks
   it to extend to the second, and asks that one to extend to the relay. The
   two hops are chosen from your registries at random, run by two different
   operators, neither of them the relay's operator. So the relay and the
   broker see the second hop's address, the first hop sees yours but not
   which relay you use, and no single operator sees both.

Each side applies `--private` for itself; the sender's choice does not cover
the recipient, and the other way round. To make it the default, run
`catdrop config set private true`; `--private=false` overrides it once.

A private transfer tells you what it is doing:

```
· relay-only through hop-a.example.net:8443, hop-b.example.com:8443: the recipient is not told this
  machine's addresses, the relay and the broker see the last hop's, and only the first hop sees this
  machine's
· meeting the other side at node.example.org (public node node-example-org)
```

**What it costs.** Every byte crosses two hops and the relay, so transfers are
slower, and you depend on three volunteers' machines instead of one. A
private sender does not measure which node is nearest, since measuring means
connecting to each one from your own address; it picks one at random.

**When the registries cannot supply a chain** (too few nodes run hops, or too
few different operators), catdrop does not fail. It carries on with the first
half alone and says so, on both sides:

```
! the registries do not list two hops run by different people, neither of them the relay's operator, so
  the relay will see this machine's IP address. The other side still will not
· relay-only: the recipient is not told this machine's addresses; the relay still sees its IP
```

The same happens when your relay is not one of the listed nodes, because
listed hops only forward to listed nodes, and when there is no registry at
all. A recipient whose registries offer no chain to the broker serving its
link is warned before the link is fetched, since that broker will then see
its address.

**What it does not hide.** It is not Tor and is much weaker than Tor:

- The first hop sees your IP address. The relay and the broker see the last
  hop's.
- Anyone who can watch both ends (the two first hops, or the networks around
  you and the other person) can match the two sides by timing and size. There
  is no padding and no cover traffic.
- "Different operators" means different names in the registry. The registry's
  maintainer vouches for them; nothing proves two operators are different
  people, or that a node does not log. A maintainer who lists colluding nodes
  under different names defeats the second half entirely.
- The registry itself is fetched directly from your address, unless you set a
  proxy with `via`, so whoever serves it learns that this address uses
  catdrop.
- A browser recipient cannot use hops, and its relay connection always comes
  from its own address.

**Doing it by hand.** `--relay-only` is the first half alone. `--hops=a,b`
names the hop chain yourself instead of taking one from the registries, and
`--via=socks5://127.0.0.1:9050` reaches the relay and the broker (or the first
hop) through a SOCKS5 proxy such as Tor. Both imply `--relay-only`. A single
hop gets a warning, since it sees both ends.

## The network: nodes and registries

A *node* is one server, run by one operator, with a relay, usually a hop and a
broker, and optionally the browser app. A *broker* holds short links: it
stores each invitation sealed under a key that stays in the link's `#` part,
so it holds data it cannot open, in memory, until the link is used or
expires.

A *registry* is a list of nodes (name, operator, country, relay, hop, broker)
in one JSON file, signed with an ed25519 key, and served from any HTTPS
address. You trust it by its key, not by where the file comes from: the
address you add ends in `#regkey:...`, and catdrop refuses a list that key did
not sign.

```sh
$ catdrop nodes
NAME   OPERATOR       WHERE  RELAY              HOP  SHORT LINKS
alpha  Alice Example  DE     alpha.example.org  yes  yes
beta   Bob Example    NL     beta.example.net   yes  yes
gamma  Carol Example  FR     gamma.example.com  yes  yes
```

`catdrop nodes ping` adds a column with how quickly each relay accepts a
connection from you, which shows each of them your address unless `via` names a
proxy. `catdrop nodes update` fetches every registry again now; otherwise a
list is refreshed when it is more than six hours old. `catdrop nodes remove
<url>` drops one. If a registry cannot be reached, its last good list is used
until that list expires.

**How a node is picked.** With registries and no relay of your own,
`catdrop send` measures how quickly a random sample of up to six nodes
answers, and picks at random among the three fastest, preferring nodes that
offer short links. Picking at random spreads the load, and means no single
operator sees every client in a region. Each measurement is a connection from
your address to that node.

**Who you are trusting, and for what.**

- *The registry's maintainer* decides which nodes you are offered. A
  dishonest one can list only machines it controls, or one operator under
  several names, and so see more of who talks to whom, or list dead nodes to
  stop you working. It can never read your files.
- *A node's operator* sees, on the relay, the addresses that connect, their
  keys, who sends to whom, how much and when (see
  [What is protected](#what-is-protected-and-what-is-not)). On the broker, it
  sees the address that stored and the one that fetched a link. It cannot read
  the files or open the invitations.
- *The operator of a node whose browser app you use* is trusted completely by
  a browser recipient: the page is the code that holds the key and writes the
  file. The command-line client does not depend on this.

Lists are valid for at most 90 days, so a maintainer who stops signing
cannot leave a list in use forever. catdrop refuses a list older than one it
has already seen from the same registry, so whoever serves the file cannot
roll you back to an earlier list.

## Running a node

`catnode` is everything catdrop needs from a server, in one program: the
relay (DERP, with WebSockets for browsers), STUN, a hop for private transfers,
the broker, and optionally the browser app. On an Ubuntu or Debian server, one
command installs it, and upgrades it when run again:

```sh
$ curl -fsSL https://github.com/kirillleventcov/catdrop/releases/latest/download/install.sh | sudo bash
```

It needs no domain name: without one the node is named after the server's
address. [deploy/README.md](deploy/README.md) compares this with the other
ways (pasted into a new server's settings, Docker, Fly.io, Cloudflare for the
page and short links). To run it yourself, with ports 443/tcp, 80/tcp,
3478/udp and 8443/tcp open:

```sh
$ catnode --hostname=node.example.org --acme --operator='Your Name' --country=DE
```

It gets its certificate from Let's Encrypt (or takes `--cert` and `--key`),
and prints its registry entry as the one line on standard output; send that
line to a registry's maintainer to be listed. `--registry=<address>` keeps the
hop's list of permitted destinations in step with every node your registries
list, so clients can chain through it.

[deploy/node/README.md](deploy/node/README.md) covers systemd and Docker in
detail, what you can and cannot see as an operator, bandwidth, and every flag.

## Running a registry

Anyone can run a registry. The private key is the registry: keep it offline
and backed up.

```sh
$ catdrop registry keygen --out=registry.key
regkey:sp9cNX0428TDaU5NiHWyTURJFkw4LijTZYQ-gpS0dmw
· the private key is in registry.key; keep it offline and backed up
· people trust your registry as: https://<where you serve it>#regkey:sp9cNX0428TDaU5NiHWyTURJFkw4LijTZYQ-gpS0dmw
```

Collect the entries operators send you into a JSON array, `nodes.json`:

```json
[
 {"name":"alpha","operator":"Alice Example","country":"DE","relay":"alpha.example.org","hop":"alpha.example.org:8443","broker":"https://alpha.example.org"},
 {"name":"beta","operator":"Bob Example","country":"NL","relay":"beta.example.net","hop":"beta.example.net:8443","broker":"https://beta.example.net"}
]
```

Sign it, and publish the output at any HTTPS address:

```sh
$ catdrop registry sign --key=registry.key --name='Example nodes' --out=registry.json nodes.json
✓ signed 2 nodes, valid until 2027-01-15, for key regkey:sp9cNX0428TDaU5NiHWyTURJFkw4LijTZYQ-gpS0dmw
$ catdrop registry verify 'https://nodes.example.org/registry.json#regkey:sp9cNX0428TDaU5NiHWyTURJFkw4LijTZYQ-gpS0dmw'
✓ "Example nodes" is signed by a key you gave, lists 2 nodes, and is valid until 2027-01-15
NAME   OPERATOR       WHERE  RELAY              HOP  SHORT LINKS
...
```

A list is valid for 30 days by default (`--days`, at most 90). Sign it again
before then, even if nothing changed: clients stop using an expired list.
Every new list must be issued later than the last, which `sign` does by
stamping the current time.

Signing checks every entry. A node name is 1 to 32 characters of a-z, 0-9 and
`-`; host names are lower case; a broker is a bare `https://` origin; two
nodes may not claim the same relay or hop host. To change keys, sign with the
new key alongside the old (`catdrop registry resign --key=new.key
registry.json` adds a signature), publish the new key, and drop the old
signature once your users have moved.

Your admission policy is the only defence against one party joining under
several names, and "different operators" in a private transfer means
whatever you vouch for. The format and its rules are documented in
[internal/registry/doc.go](internal/registry/doc.go).

## How it works

```
                 ┌──────────────────────────────┐
                 │  broker (on a node, or the   │
                 │  Cloudflare Worker)          │
                 │  stores only sealed blobs    │
                 └──────────────┬───────────────┘
        POST sealed invite      │      GET sealed invite
                 ┌──────────────┴───────────────┐
                 │                              │
        ┌────────┴──────────┐          ┌────────┴──────────┐
        │   catdrop send    │          │ catdrop get, or   │
        │                   │          │ the browser       │
        └────────┬──────────┘          └────────┬──────────┘
                 │      ┌────────────────┐      │
                 └──────┤ relay (DERP)   ├──────┘
                        └────────────────┘
                 │                              │
                 └───── direct UDP if both ─────┘
                        sides are native and
                        neither is private
```

1. **The sender starts.** `catdrop send` builds a manifest of the files
   (names, sizes, per-chunk BLAKE3 hashes), generates a fresh WireGuard key
   for the relay it chose, and starts listening in the tunnel. The tunnel
   address and a fresh session secret make up the invitation.

2. **The invitation travels out of band.** Either catdrop prints the
   `catdrop1_` string, or it seals the invitation under a random key, posts
   the ciphertext to a broker, and prints a link with the key after the `#`.
   Browsers and catdrop never send that part to a server. The broker counts
   how many times the link is fetched and deletes it when the count runs out
   or it expires. An invitation for anyone is never posted to a broker.

3. **The recipient dials.** `catdrop get` (or the WebAssembly client in the
   browser) connects to the same relay and completes the WireGuard handshake
   through it. Native peers then try to set up a direct UDP path; browsers,
   and private sides, stay on the relay.

4. **HELLO, then lock.** Inside the tunnel the client sends the session secret
   and its public key. The sender checks the key against the connection, and
   once as many recipients as the invitation is for have arrived, tells the
   tunnel to accept only their keys from then on. Everyone else is dropped at
   the handshake, without a reply.

5. **Transfer.** A small framed binary protocol runs inside the tunnel: the
   client fetches the manifest, then requests chunk ranges, verifying each
   chunk's hash as it lands. An inbox runs the same protocol the other way.

6. **DONE.** When a recipient has every file, verified, or a visitor has
   uploaded everything it came to upload, its client says so with a DONE
   frame. The sender counts a recipient as finished on that word alone, not
   on what it has written, so a recipient who resumes from a new invitation
   after the sender restarted also finishes it, and a visitor who disconnects
   without DONE has not finished. The sender takes the client's word for
   it; a client that says so early only cuts itself off.

Every frame is one type byte, a four-byte big-endian payload length, and the
payload. One connection carries one conversation at a time, with no
pipelining:

| Type | Direction | Payload |
|------|-----------|---------|
| `0x01` HELLO | client to sender | version, 32-byte session secret, client identity |
| `0x02` MANIFEST | client to sender | none |
| `0x03` GET | client to sender | file index, offset, length |
| `0x04` PUT_BEGIN | client to sender | relative path, size |
| `0x05` PUT_DATA | client to sender | bytes |
| `0x06` PUT_END | client to sender | none |
| `0x07` DONE | client to sender | none: the client has all it came for, or has sent all it had |
| `0x81` OK | sender to client | none |
| `0x82` ERR | sender to client | message |
| `0x83` MANIFEST_RES | sender to client | the manifest, as JSON |
| `0x84` DATA | sender to client | bytes of the GET in flight |
| `0x85` END | sender to client | none: ends a run of DATA |

[internal/wire/frame.go](internal/wire/frame.go) is the definition, and
`web/src/wire.ts` mirrors it.

Three mechanisms bind an invitation to its recipients, strongest first:
`--allow` (silence for everyone else from the first packet), the lock after
the first N recipients (silence for everyone else after that), and the session
secret alone (the fallback for a peer with no stable identity, which protects
the contents but not the fact that a sender is there). Between the sender
starting and its last admitted recipient connecting, anyone holding the
invitation can complete a handshake and confirm a sender is there.

**Keys.** The sender's key is new on every run, so an invitation dies with
the process. `--identity=<file> --i-understand-saved-keys` reuses a saved key
from `tailcat genkey`, which gives every run the same address: anyone who
held an old invitation can reach the new run. The recipient's key is
persistent (in the browser, in `localStorage`), because a sender that has
locked to it drops any other key, so a recipient that changed key could never
resume. With `--private`, `--hops` or `--via`, catdrop presents a key derived
from that one for each invitation, so a relay cannot tell that two sessions
share a recipient; it is the same on every reconnect, so resume still works.
An invitation made with `--allow` admits only the printed key, so catdrop
presents that one, and says so.

## What is protected, and what is not

Read this before you rely on catdrop, and before you describe it to anyone
else.

**Always protected.** The contents of your files, against everyone but the
two ends: the relay, the hops and any network in between carry WireGuard
ciphertext, and no copy is stored anywhere. The broker holds invitations it
cannot open. Every chunk is checked against the hash in the manifest as it
arrives, so damaged data is never written as part of a finished file.

**Who learns what.** "Your address" means your public IP address; "default" is
a transfer without `--private`.

| Who | Default | With `--private` and a two-hop chain |
|-----|---------|-------------------------------------|
| The other side | your public and local addresses | not your addresses |
| The relay's operator | your address; your key; which keys talk, how much, when | the last hop's address; the same traffic pattern |
| The broker's operator | the address that stored the link and each one that fetched it | the last hop's address |
| The first hop | (no hop) | your address, and the second hop it extends to |
| The second hop | (no hop) | the first hop's address, and the relay |
| Nodes measured before sending | that your address uses catdrop | (no measuring) |
| Whoever serves a registry | that your address uses catdrop | the same |
| Anyone who forwards the invitation | nothing, once it is used; before that, they can take your place | the same |

If `--private` warned that it found no hop chain, only the first row's
protection applies: the relay and the broker see your address, as in the
default column, and the other side still does not.

**Not protected, in any mode:**

- **Traffic analysis.** File sizes and timing are visible to the relay, and
  to anyone watching both ends. There is no padding, no cover traffic and no
  fixed-rate sending.
- **A recipient who forwards an invitation before using it**, or an
  invitation for anyone, which is public by design.
- **Revocation.** A link that has been used up stops anyone new from opening
  it. It does not take access away from anyone who already did. The transfer
  stops working when the sender's `catdrop send` stops, and nothing else ends
  it; that is why `--expire` always applies.
- **Colluding operators**, or a registry that lists several machines of one
  operator under different names (see
  [Private transfers](#private-transfers)).
- **A browser recipient's code.** The node serving the page can serve any
  code it likes.
- **A state-level adversary.** If that is your threat model, use OnionShare
  over Tor. catdrop is the wrong tool.

## Reference

### Commands

```
catdrop send [flags] <file or folder>...     offer files; prints an invitation
catdrop get [flags] <invitation> [folder]    download (also: receive, open)
catdrop inbox [flags] [folder]               accept uploads; prints an invitation
catdrop put [flags] <invitation> <file or folder>...
catdrop ui                                   the app
catdrop nodes [add <address> | remove <url> | update | ping]
catdrop config [set <name> <value> | unset <name> | get <name> | path]
catdrop key                                  this machine's public key, for --allow
catdrop registry keygen | sign | resign | verify
catdrop version
```

`catdrop <command> --help` lists every flag of a command. Flags may come
before or after the file names; `--` ends the flags, for a file whose name
starts with `-`.

The flags shared by `send` and `inbox`:

| Flag | Default | Meaning |
|------|---------|---------|
| `--expire` | `30m` | Stop after this long, whatever has happened. |
| `--keep` | off | Keep serving after everyone has finished, until `--expire`. |
| `--anyone` | off | No limit on who may open the invitation. |
| `--to` | `1` | How many people the invitation is for. |
| `--allow` (send) | | Recipient keys to admit, and nobody else. |
| `--pick` (send) | off | Choose files in the system's dialog. |
| `--copy` | off | Also copy the invitation to the clipboard. |
| `--qr` | off | Also draw the link as a QR code. |
| `--hint` | file count and size | What the recipient sees before connecting. |
| `--relay`, `--relay-region` | | A relay of your own, by hostname or as a DERP region file. |
| `--broker` | the node's | Where to store a short link; `none` prints the whole invitation. |
| `--ttl` | `--expire` | How long the broker keeps the link (brokers cap this at a day). |
| `--node` | nearest | Which public node to use, by name. |

The flags shared by `get` and `put`: `--yes` (get: do not ask),
`--ephemeral`, `--identity=<file>`, and `--out=<folder>` (get).

The flags every transfer command takes: `--private`, `--relay-only`,
`--hops`, `--via`, `--ca=<pem>` (extra certificates to trust, for nodes of
your own), `--config=<file>`, `--json`, `--control`, and `--verbose`, which
writes peer keys and IP addresses.

### Settings

`catdrop config` shows every setting and what it means; `catdrop config path`
prints where they are kept (`~/.config/catdrop/config.json` on Linux,
`~/Library/Application Support/catdrop/config.json` on macOS). A flag given
on the command line wins over a setting.

| Setting | Meaning |
|---------|---------|
| `registries` | Signed lists of public nodes, comma separated. `catdrop nodes add` edits it. |
| `relay` | Hostname of your own relay; several, comma separated, are alternates. |
| `relay-region` | Path to a DERP region file, instead of `relay`. |
| `broker` | Base URL to store short links at. |
| `node` | Name of the public node to prefer. |
| `private` | `true` (or `yes`, `on`) makes every transfer private. |
| `hops` | A fixed hop chain for private transfers. |
| `via` | A SOCKS5 proxy for private transfers. |
| `ca` | A PEM file of certificates to trust besides the system's. |
| `download-dir` | Where downloads and an inbox go when no folder is given. |

`hops` and `via` apply only to transfers that are private or relay-only.
Fetching the registries, and `catdrop nodes ping`, go through `via` always.

### Events, for programs

`--json` writes one JSON object per line to standard output instead of text;
the app reads exactly this. Each has an `event` field:

| Event | Fields | Meaning |
|-------|--------|---------|
| `log` | `level` (`info`, `warn`), `message` | A message for the person watching. |
| `hashing` | `file`, `done`, `total` | Preparing an offer. |
| `offer` | `mode`, `files`, `total_size` | What the sender offers. |
| `network` | `relay`, `node`, `private`, `hops`, `via`, `broker` | How this side reaches the other. |
| `invitation` | `invitation`, `kind` (`link`, `direct`), `mode`, `expires_at`, `recipients` or `anyone` | What to hand over. |
| `peer` | `peer`, `state` (`connected`, `done`, `gone`), `peers_done` | A recipient, on the sending side. |
| `progress` | `file`, `done`, `total`, `overall_done`, `overall_total`, `peer` | Bytes moved. |
| `received` | `file`, `path`, `total` | A file arrived in an inbox. |
| `opened` | `hint` | An invitation was opened. |
| `connecting` | | The tunnel is coming up. |
| `manifest` | `mode` (`send`, `receive`), `files`, `total_size` | What the other side offers or accepts. |
| `stalled` | | Nothing has crossed for a few seconds, though the connection is still there. The next `progress` says it goes on. |
| `reconnecting` | | The connection dropped and is being made again. The next `progress` says it goes on. |
| `saved`, `uploaded` | `file`, `path` | One file done. |
| `end` | `reason` (`complete`, `expired`, `interrupted`, `error`), `message`, `code` | Always the last event. `expired` carries a message when not everyone the invitation was for finished. `code` names an error a program may want to act on: `setup` (no relay or registry), `relay` (the relay cannot be reached), `invitation` (not one, incomplete, or gone), `unreachable` (the other side did not answer), `lost` (the connection dropped halfway and could not be made again; what arrived is kept), `dropbox` and `offer` (opened with the wrong command), `unclaimed` (expired before everyone finished). |

A sending session, with the `hashing`, `log` and intermediate `progress`
events left out:

```
{"event":"offer","mode":"send","files":[{"name":"beach.jpg","size":1200000}],"total_size":1200000}
{"event":"network","relay":["node.example.org"],"broker":"https://node.example.org"}
{"event":"invitation","mode":"send","invitation":"https://node.example.org/i/cD7SkXijhjqtxoeTB3nHww#uZFm2iuhYa6twQrc0t2kpryYMz_QnsSi-nzM2blERDg","kind":"link","expires_at":1797437645,"recipients":1}
{"event":"peer","peer":"e7bd5e","state":"connected"}
{"event":"progress","done":1200000,"total":1200000,"peer":"e7bd5e"}
{"event":"peer","peer":"e7bd5e","state":"done","peers_done":1}
{"event":"end","reason":"complete"}
```

With `--control`, catdrop also reads instructions from standard input, one
JSON object per line: `{"cmd":"stop"}`, and for `get`,
`{"cmd":"accept","dir":"..."}` or `{"cmd":"cancel"}` once the `manifest`
event has arrived. Closing standard input stops it, as Ctrl-C would.
`get --json` needs `--yes` or `--control`. Pass `-` instead of the invitation
to read it from the `CATDROP_INVITATION` environment variable, which other
users of the machine cannot read the way they can read a command line.

## Repository layout

```
cmd/catdrop/          the command-line client
cmd/catnode/          the node: relay, STUN, hop, broker, web app
cmd/cathop/           a stand-alone hop
cmd/catdropwasmbuild/ builds the browser client
internal/engine/      what a transfer does, reported as events
internal/transport/   the ONLY package importing tailcat
internal/wire/        framing and manifest
internal/dropfs/      manifests, .part files, resume state
internal/session/     the request/response conversation in the tunnel
internal/invite/      sealed invitations and the broker client
internal/registry/    signed node lists, and choosing nodes and hops
internal/hop/         hop chains, and a hop's forwarding
internal/via/         the SOCKS5 proxy behind --via
internal/node/        catnode's servers
internal/broker/      catnode's in-memory broker
internal/config/      the settings file
internal/desktop/     clipboard and file dialogs
internal/human/       sizes, counts and times in words
internal/qr/          QR codes
internal/ui/          the app behind 'catdrop ui'
internal/e2e/         end-to-end tests over a real tunnel
wasm/                 browser client entry point
web/                  browser app, and the Worker that serves it and short links
worker/               the Cloudflare Worker broker
deploy/               the ways to deploy, and the installer for a server
deploy/node/          running catnode: systemd, Docker
deploy/fly/           running catnode on Fly.io
deploy/derper/        running a bare derper relay
scripts/              a bare local relay, without catnode
testdata/             vectors shared by Go and TypeScript
```

`internal/transport` is the only package that imports tailcat, whose README
says its Go API, CLI flags, output format and wire format may all change, so
a breaking upstream change touches one directory. tailcat is pinned by commit
in `go.mod`; read it from the module cache with
`go list -m -f '{{.Dir}}' github.com/tailscale/tailcat`. The implementation
was verified against tailcat `8892941` (2026-08-29) and `tailscale.com` at
`246c82a` (2026-07-20); re-check the assumptions recorded in that package's
comments on every bump.

## Development and tests

```sh
$ make test          # go vet, go test, and the TypeScript tests
$ make web           # build the browser client into web/public
$ make dev-node      # a node on 127.0.0.1 to try things against
```

The end-to-end tests start a real relay in-process and run transfers through a
real tunnel: folders, several recipients and no limit, resume, inbox, the lock,
and the drain on exit. The command-line tests start three nodes and a signed
registry and run `send` and `get` with nothing else configured. Relay-only mode
is checked by a tap between the peers and the relay that reads every packet
delivered and fails on any address a peer is sent, with a control run showing
the tap catches them in the default mode. `--via` is checked with a relay whose
name only a stand-in SOCKS proxy can resolve. `--hops` is checked with two hops
per side in separate processes: each hop's log, and the relay's, must show its
two neighbours only. The vectors in `testdata/`, for the wire format, for safe
file names and for sizes, are checked by both the Go code and the TypeScript
mirror, so the two cannot drift apart silently. The browser app's tests run its
whole client against a sender in memory that drops, stalls and refuses.

The Cloudflare Worker broker and the browser app can be run locally with
`wrangler dev`; see [worker/README.md](worker/README.md) and
[web/README.md](web/README.md). A node with `--web-dir=web/public` serves the
same app with no Cloudflare account.

## Known limits

- **Browser transfers always go through the relay**, and every byte crosses it
  twice. The browser's side of the tunnel is WebAssembly on one thread and
  manages a few megabytes a second at best, 2 to 6 on the machine this was
  written on, where `catdrop get` did 60 through the same relay. A browser
  cannot hole punch, use hops, send files, or run an inbox; it can download,
  and upload into an inbox.
- **Firefox and Safari cannot stream downloads into a folder.** There the
  browser holds everything until the last byte is in: up to 512 MiB in memory,
  and more than that in the site's private storage on disk, if the browser has
  room there. If it has not, the page says so before fetching anything. Use
  `catdrop` or a Chromium-based browser for very large transfers.
- **A link opens the browser app only if its node serves it** (`catnode
  --web-dir`). Other nodes answer the link with a short page that says how to
  open it with `catdrop get`. Nothing in a registry says which nodes serve
  the app.
- **Short links last at most a day**, whatever `--expire` says, because
  brokers cap how long they keep one; a node's broker also loses its links
  when it restarts. A direct invitation (`--broker=none`) lasts as long as the
  sender runs.
- **The sender's peer table is never pruned.** Until the invitation locks
  (and with `--anyone`, never), anyone holding it can handshake repeatedly
  under fresh keys and grow it. `--expire` bounds the damage.
- **One stream per connection.** No pipelining and no multiplexing, because
  the browser client is single-stream by construction.
- **Relay-only mode rests on two debug settings of Tailscale's networking
  stack**, `TS_DEBUG_ALWAYS_USE_DERP` and `TS_DEBUG_OMIT_LOCAL_ADDRS`, which
  carry no stability promise. The end-to-end tap test is what vouches for it;
  re-run `go test ./internal/e2e` on every tailcat or `tailscale.com` bump.
- **`--via` hides your address from the relay and the broker, nothing more.**
  The proxy sees which relay and broker you use, when and how much. Tailscale's
  network checks, which would probe the relay over STUN and ICMP from your
  address, are pointed at 127.0.0.1 instead.
- **Without `--via` or hops, the relay connection follows `HTTPS_PROXY`**, as
  broker requests do. That is not a substitute for either: it honours
  `NO_PROXY` and skips relays on loopback addresses, so it can connect
  directly without telling you.
- **The app's file dialogs, clipboard button and "Show in folder" have not
  been exercised on Windows or Linux.** They shell out to what each desktop
  provides (PowerShell, zenity or kdialog, `xdg-open`); where none is found
  the app asks for a typed path instead.
- **`cathop` reads its certificate once**, at start; restart it after a
  renewal. `catnode` rereads its certificate files when they change.

catdrop is young and tracks tailcat, which promises no stability of its own.
Invitations, the protocol inside the tunnel, the registry format and the flags
may all change until there is a tagged release.

## Licence

BSD-3-Clause, matching tailcat. See [LICENSE](LICENSE).
