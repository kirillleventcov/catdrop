# Running a catnode

`catnode` is everything catdrop needs from a server, in one process: a DERP
relay with STUN, a hop, the invitation broker, and optionally the browser app.
It replaces running `derper`, `cathop` and the two Cloudflare Workers side by
side, so that someone with a small VPS can run a node for other people, not
just for themselves.

| What | Where | Who uses it |
|------|-------|-------------|
| DERP relay, WebSockets included | `https://<host>/derp`, 443/tcp | every catdrop session bootstraps through a relay; browsers never leave it |
| STUN | 3478/udp | native clients learning their public address, to try a direct path |
| Hop | 8443/tcp | private transfers (`--private`, `--hops`), to reach a relay or broker without one machine seeing both ends |
| Invitation broker | `https://<host>/api/i` | the short links `catdrop send` and `catdrop inbox` print; `catdrop get <link>`; the browser app |
| Web app (optional) | `https://<host>/`, `/i/<id>` | recipients with nothing installed |
| Plain HTTP | 80/tcp | Let's Encrypt's HTTP challenge, a captive-portal check, redirects to HTTPS |

The quick ways to put one on a server are in [deploy/README.md](../README.md).
This is the detail behind them.

## Before you start

You need a machine with a public address and a DNS name that resolves to it
(an `A` record, and `AAAA` if it has IPv6). Open these ports:

| Port | Why |
|------|-----|
| 443/tcp | the relay, the broker and the web app, and Let's Encrypt's TLS-ALPN challenge |
| 80/tcp | Let's Encrypt's HTTP challenge; also redirects and the captive-portal check |
| 3478/udp | STUN |
| 8443/tcp | the hop |

```sh
ufw allow 443/tcp && ufw allow 80/tcp && ufw allow 3478/udp && ufw allow 8443/tcp
```

Let's Encrypt reaches the node on ports 80 and 443, so DNS has to point here
before the first start, or certificate issuance fails (and is rate limited if
you retry too eagerly).

## Run it with systemd

[`deploy/install.sh`](../install.sh) does all of this:

```sh
curl -fsSL https://github.com/kirillleventcov/catdrop/releases/latest/download/install.sh | sudo bash
```

By hand, or from your own build, with Go 1.26.10 or later:

```sh
go install github.com/kirillleventcov/catdrop/cmd/catnode@latest
sudo install -m 0755 "$(go env GOPATH)/bin/catnode" /usr/local/bin/catnode
sudo useradd --system --home /var/lib/catnode --shell /usr/sbin/nologin catnode
sudo install -d /etc/catnode
sudo tee /etc/catnode/catnode.env >/dev/null <<'EOF'
CATNODE_HOSTNAME="node.example.org"
CATNODE_ACME="true"
CATNODE_OPERATOR="Your Name"
EOF
sudo cp catnode.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now catnode
journalctl -u catnode -n 20
```

The unit runs as an unprivileged `catnode` user with only the capability to
bind ports below 1024, and keeps its state in `/var/lib/catnode`. Its settings
are in `/etc/catnode/catnode.env`: every [flag](#flags) can be set there,
`--hop-allow` as `CATNODE_HOP_ALLOW` and so on. `--acme` accepts Let's Encrypt's
terms of service.

If a certificate for the name is already managed elsewhere (certbot, say),
set `CATNODE_CERT` and `CATNODE_KEY` to its files instead of `CATNODE_ACME`;
the installer leaves that alone when it upgrades. catnode rereads those files
within a minute of them changing, so a renewal needs no restart. They must be
readable by the `catnode` user.

To run your own build through the installer, `make dist-node` and give it the
archive: `sudo ./install.sh --archive=catnode-linux-amd64.tar.gz`.

## Run it with Docker

```sh
curl -fsSLO https://raw.githubusercontent.com/kirillleventcov/catdrop/main/deploy/node/docker-compose.yml
echo 'CATNODE_HOSTNAME=node.example.org' > .env
docker compose up -d
docker compose logs catnode
```

`CATNODE_OPERATOR`, `CATNODE_COUNTRY` and `CATNODE_REGISTRY` can go in `.env`
too; for any other flag, add its variable to the compose file. From a checkout,
`docker compose up -d --build` in this directory builds the image instead of
fetching it. The image serves the browser app; read [what that asks of the
people who use it](#what-you-can-see-as-an-operator-and-what-you-cannot).

The image is a static binary on `distroless/static` (no shell, no package
manager), running as user 65532, with a read-only root file system and every
capability dropped. State lives in the `catnode-data` volume at `/data`.

Running unprivileged and still binding 443 and 80 works because Docker lets
any user bind low ports inside a container's own network namespace
(`net.ipv4.ip_unprivileged_port_start=0`, which the compose file sets
explicitly). That is why the compose file uses Docker's default bridge network
rather than `network_mode: host`: on the host's network that setting is the
host's, and the container would have to run as root. The cost of the bridge
network is IPv6: unless IPv6 is enabled in Docker, a connection over IPv6
reaches the container through Docker's userland proxy, so the node sees the
proxy's address instead of the client's (the broker's rate limit then counts
all IPv6 clients as one, and STUN answers them wrongly). For a node that
serves IPv6 properly, enable IPv6 in Docker or run catnode under systemd.

## Check that it works

On start, catnode says what is running and prints one line on stdout, the
node's registry entry (see below). Then, from anywhere:

```sh
curl -sI https://node.example.org/generate_204     # 204
curl -s  https://node.example.org/                 # what this server is
```

And with catdrop itself, from two machines (or two terminals):

```sh
catdrop send --relay=node.example.org --broker=https://node.example.org report.pdf
catdrop get '<the link it printed>'
```

To try the hop, use it from both sides with `--hops=node.example.org:8443`.

## What the hop extends to

A hop always extends to its own node. Beyond that it extends only to what it
is told about, and nothing else is ever reachable through it:

- `--hop-allow=other.example,...` names other hops, relays and brokers, as
  `host[:port]` (port 443 unless given).
- `--registry=<address>` (comma separated for several, each
  `https://...#regkey:...`) adds every hop, relay and broker the registries
  list, and refetches them every hour, so that clients choosing a chain from
  those registries can pass through you. It leaves out the other machines of
  your own operator name, which no client would chain to from yours, and any
  address given as an IP literal that is not public (unless the hop may
  connect to private addresses, below). If a registry cannot be fetched, its
  last good list keeps contributing until that list expires, and then stops.

A name in those lists resolves to whatever its owner points it at, so a hop
also checks the address it is about to connect to, after resolving the name.
It refuses loopback, private, link-local and other non-public addresses, the
IPv6 forms that embed an IPv4 address, and this machine's own addresses on
any port but its node's relay port. `--hop-allow-private` turns the check for
non-public addresses off, for testing on one machine or a private network;
`--dev` implies it.

## What you can see as an operator, and what you cannot

Read this before you run a node for other people, and before you describe it
to them. It is the [main README's threat model](../../README.md#what-is-protected-and-what-is-not)
seen from your side of it.

**You cannot see** the files, or anything else inside a tunnel: the relay
forwards WireGuard ciphertext between peers and holds no key to it. You cannot
open the invitations the broker stores either; each is sealed under a key that
travels only in the link's `#fragment`, which browsers and `catdrop` never send
to a server.

**You can see**, whether or not you choose to look:

- **On the relay:** the IP address of every client that connects (or of the
  proxy or last hop it came through), each client's public key, which keys
  send to which, how many bytes, and when. That is enough to tell that two
  addresses exchanged a file of a certain size at a certain time. A sender's
  key is fresh for each invitation by default; a recipient's is per
  invitation when it uses `--private`, `--via` or `--hops`, and otherwise
  stays the same across sessions, which lets you link them.
- **On the broker:** the address that stored an invitation and the address
  that fetched it, at the moment of each request, and the size of the sealed
  blob. The broker itself keeps none of this: no access log, no stored
  address (the rate limiter keeps a salted hash of it for at most one window,
  under a salt that exists only in memory), and stored invitations exist only
  in memory and are gone on restart.
- **On the hop:** the address of the machine before it and the name of the
  machine after it, and byte counts and timing. It cannot read what it
  carries, which is wrapped in TLS to the next machine.

**What the defaults log:** nothing that names a client. `--verbose` logs the
relay's and the hop's per-connection messages, including addresses. Don't run
with it unless you are debugging, and don't keep that log.

**If you serve the web app, browser recipients trust you completely.** The
page you serve is the code that reads the key in the link's fragment, runs
the WireGuard client, and writes the file. A modified page could send any of
that anywhere, and the recipient could not tell. This is not specific to
catnode (whoever deploys the Cloudflare Workers is in the same position), but
on a public network of nodes it means a browser recipient's protection is
exactly as good as the operator of the node whose link they open. Native
`catdrop` users run their own code and do not depend on you for this. Serve
the app only from a build you made yourself from a commit you trust.

**Nothing here proves any of this to your users.** You could run a modified
catnode that logs everything above. That is why catdrop's design keeps the
contents out of your reach, and why a private transfer chooses two hops run by
two different operators, neither of them the relay's.

## Bandwidth and memory

- **Direct transfers bypass the relay.** Two native clients that can hole
  punch use the relay only to find each other, then send directly. They cost
  you almost nothing.
- **Relay-only and browser transfers cross the relay twice**, in from the
  sender and out to the recipient. That covers every browser recipient (a
  browser cannot hole punch) and every client using `--private`,
  `--relay-only`, `--via` or `--hops`. A 1 Gbit/s link carries at most about 500 Mbit/s of such
  transfers, before overhead, and egress is the main recurring cost of a node.
- **The hop carries its traffic twice as well**, in from the client and out to
  the next machine. When the next machine is this node's own relay, that
  second leg stays inside the machine, and the relay's two crossings follow.
- **The broker is small.** It holds at most 50,000 invitations, about 210 MiB
  if every one were the maximum 4 KiB; real ones are a few hundred bytes. When
  full it refuses new ones (HTTP 507) until some expire, which takes at most a
  day. Each source may store 20 every five minutes (IPv6 sources are counted
  per /64).
- **New connections are rate limited** before any TLS work: 50 a second, with
  bursts of 500, per listener. This protects the machine, not fairness between
  clients.

## Restarts

Clients reconnect to the relay by themselves. Transfers in flight over the
relay or the hop break; `catdrop` resumes from where it stopped when run
again, a browser tab offers to reconnect. **Pending short links are lost**:
the broker is in memory by design, so a link not yet opened stops working. Its
sender is unaffected and can print a new one, and a link lives at most a day
anyway.

The relay's key is kept in `<data-dir>/relay.key`, in the same format as
`derper`'s key file, so you can bring a derper's identity along by copying
its file there (mode 0600, owned by the catnode user).

## Getting listed

A registry is a signed list of nodes that catdrop clients choose relays and
hops from (see the [main README](../../README.md#the-network-nodes-and-registries)).
There is no official one yet; anyone can run one with `catdrop registry`.

The one line catnode prints on stdout at start is your node's registry entry.
On stderr, just before it, catnode says whether a registry would accept the
entry as it stands, and why not if it would not:

```
catnode: registry entry (send the next line to a registry maintainer to get listed):
{"name":"node-example-org","operator":"Your Name","country":"DE","relay":"node.example.org","hop":"node.example.org:8443","broker":"https://node.example.org"}
```

To have your node listed, send that line to the registry's maintainer,
together with how to reach you if something goes wrong. Set `--operator` and
`--country` (a two-letter ISO code, upper case) before you do, and `--name`
if you want a name other than the one made from the hostname. Then start the
node with `--registry=<that registry's address>`, so that your hop forwards
to the other nodes it lists. The fields:

| Field | Meaning |
|-------|---------|
| `name` | the node's name, 1 to 32 of a-z, 0-9 and `-`, not starting with `-` (default: made from the hostname, `node.example.org` becoming `node-example-org`) |
| `operator` | who runs it, 1 to 64 printable characters; clients treat two nodes with the same operator (ignoring case and spacing) as one party |
| `country` | where it runs, if given |
| `relay` | the DERP relay, `host` or `host:port` (port 443 unless given) |
| `stun_port` | STUN's UDP port; absent means 3478, `-1` means none |
| `hop` | the hop, `host:port`, if the node runs one |
| `broker` | the broker's base URL, also where the web app is served, if the node runs one |

## Flags

```
catnode --hostname=<name> --acme [flags]
catnode --hostname=<name> --cert=<file> --key=<file> [flags]
catnode --dev [flags]
```

Each can be set in the environment instead: `--hop-listen` as
`CATNODE_HOP_LISTEN`, and so on. The command line wins.

| Flag | Default | Meaning |
|------|---------|---------|
| `--hostname` | | The name clients reach this node by, which its certificate carries. Required unless `--dev`. |
| `--acme` | `false` | Get a certificate from Let's Encrypt. |
| `--acme-email` | | The same, with this contact address. |
| `--acme-directory` | Let's Encrypt | Another ACME CA, by its directory URL. |
| `--cert`, `--key` | | A PEM certificate chain and key for `--hostname`, reread when they change. |
| `--dev` | `false` | Run on 127.0.0.1 with a self-signed certificate, for trying catdrop on one machine. |
| `--data-dir` | per OS (`/var/lib/catnode` as root on Linux) | The relay key, certificates, and in dev mode the region file. |
| `--listen` | `:443` | HTTPS for the relay, the broker and the web app. |
| `--http-listen` | `:80` | Plain HTTP; `""` disables it. |
| `--stun-port` | `3478` | STUN's UDP port, on the host of `--listen`; `-1` disables it. |
| `--stun-host` | | The address STUN listens on, if not the host of `--listen`. |
| `--hop-listen` | `:8443` | The hop's address; `""` disables the hop. |
| `--hop-allow` | | Other hops, relays and brokers the hop may extend to, as `host[:port]` (port 443 unless given). |
| `--registry` | | Registries this node is listed in, each `https://...#regkey:...`; the hop also extends to every node they list, refreshed hourly. |
| `--hop-allow-private` | `false` | Let the hop connect to loopback and private addresses, and keep such addresses from `--registry`, for testing. Implied by `--dev`. |
| `--no-broker` | `false` | Do not run the invitation broker. |
| `--web-dir` | | Serve the built browser app from this directory. Without it, a short link opened in a browser gets a small static page saying how to open it with `catdrop get`. |
| `--name`, `--operator`, `--country` | name made from `--hostname` | The node's registry entry. An invalid `--name` stops catnode from starting. |
| `--verbose` | `false` | Log per-connection messages. **Writes clients' IP addresses.** |

## Trying it on one machine

From the repository root:

```sh
make dev-node
```

That builds the programs and runs `bin/catnode --dev`, which listens on
127.0.0.1 only (3340 for HTTPS, 3478 for STUN, 8443 for the hop), makes a
self-signed certificate, and writes a `region.json` pinning it by hash. It
prints the exact `catdrop send` and `catdrop get` commands to try, and the
three `catdrop config set` lines that save them. To run a second dev node
beside the first, give it its own `--data-dir`, `--listen`, `--hop-listen` and
`--stun-port`. It replaces `scripts/local-relay.sh`, with a broker and a hop
added, and no openssl needed.

A dev node's operator is `dev` unless `--operator` says otherwise. Several dev
nodes with different `--name`, `--operator` and ports, all started with
`--registry=<a registry file listing them>`, make a small network on one
machine that private transfers can chain through. A registry address may be a
local file path, followed by `#regkey:...` as usual.
