# Deploying catdrop

What catdrop needs from a server is a *node*: a relay where two people's
machines meet, and short links and the browser app beside it. One small server
is enough, and it serves everyone you send to.

| | You get | You need | Cost |
|---|---|---|---|
| [**A server, one command**](#a-server-one-command) | everything | an Ubuntu or Debian server | the server |
| [**A new server, nothing to log in for**](#a-new-server-nothing-to-log-in-for) | everything | an account with a hosting provider | the server |
| [**Docker**](#docker) | everything | a server with Docker, a DNS name | the server |
| [**Fly.io**](#flyio) | everything | `flyctl` and an account | a small machine and an IPv4 address |
| [**Cloudflare**](#cloudflare) | the browser app and short links, **no relay** | an account, Go, Bun | the free plan will do |

If in doubt, take the first. The smallest server a provider sells will do; what
a relay uses is [bandwidth](node/README.md#bandwidth-and-memory).

Whichever you choose, tell `catdrop` on your own computer about it once, with
the two lines each of them prints:

```sh
catdrop config set relay node.example.org
catdrop config set broker https://node.example.org
```

The people you send to configure nothing; the link says where to go.

## A server, one command

```sh
curl -fsSL https://github.com/kirillleventcov/catdrop/releases/latest/download/install.sh | sudo bash
```

It asks for a DNS name and for who runs the node; both may be left empty. With
no name, the node is named after the server's address, as
`203-0-113-7.sslip.io`, a public service that resolves such names. That is fine
to start with. A name of your own is better for keeps: links carry it, and
changing it later means telling everyone's `catdrop` again.

It then checks that DNS points here and that ports are free, installs `catnode`
as a systemd service under a user of its own, opens the ports if `ufw` or
`firewalld` is on, and waits until the certificate has arrived. **Many
providers have a firewall of their own** in their control panel: allow 443/tcp,
80/tcp, 8443/tcp and 3478/udp there.

If the name is on Cloudflare, set its record to "DNS only". Their proxy does
not pass the relay's traffic on.

| To | Run |
|----|-----|
| upgrade | the same command again; settings and keys stay |
| answer the questions beforehand | `... \| sudo bash -s -- --yes --hostname=node.example.org --operator='Your Name'` |
| change a setting | edit `/etc/catnode/catnode.env`, then `systemctl restart catnode` |
| see what it is doing | `journalctl -u catnode` |
| remove it | `... \| sudo bash -s -- --uninstall` (and `--purge` for its settings and keys) |

`--help` lists the rest. Any Linux with systemd should do, on amd64 or arm64;
it is tested on Ubuntu 24.04.

## A new server, nothing to log in for

Paste [cloud-init.yaml](cloud-init.yaml) into the "user data" or "cloud
config" box when you create an Ubuntu or Debian server. It runs the installer
above on first boot. A few minutes later the node is at the server's address
with dashes for dots: `https://203-0-113-7.sslip.io`.

## Docker

```sh
curl -fsSLO https://raw.githubusercontent.com/kirillleventcov/catdrop/main/deploy/node/docker-compose.yml
echo 'CATNODE_HOSTNAME=node.example.org' > .env
docker compose up -d
```

With no DNS name, use the server's address as above: `203-0-113-7.sslip.io`.
To upgrade, `docker compose pull && docker compose up -d`.
[node/README.md](node/README.md#run-it-with-docker) has the details, among
them what to know about IPv6.

## Fly.io

```sh
git clone https://github.com/kirillleventcov/catdrop
catdrop/deploy/fly/deploy.sh my-catdrop fra
```

That makes an app at `https://my-catdrop.fly.dev`, in Frankfurt, and running it
again upgrades it. It allocates a dedicated IPv4 address, which Fly.io bills
monthly: UDP and raw TCP need one.

Fly.io passes connections on from its own addresses, so the broker's limit of
20 new links every five minutes counts everyone together there, not each
person. That is plenty for you and your friends, not for a public node.

## Cloudflare

```sh
git clone https://github.com/kirillleventcov/catdrop && cd catdrop
make deploy-cloudflare                             # at <name>.workers.dev
make deploy-cloudflare DOMAIN=drop.example.org     # or on a domain you have there
```

That builds the browser app, signs you in, creates a D1 database for the sealed
invitations, and deploys one Worker; running it again upgrades it. Give the
same `DOMAIN` each time.

**It is not a relay, so it is half of what you need.** Set `broker` to it and
`relay` to a node, a registry's or your own. A node has the page and short
links already, so this is worth it when yours does not (a bare
[derper](derper/README.md), or a node without the app), when links should
outlive the node's restarts, or when you want them on Cloudflare's network. The
people who open links then trust you and Cloudflare, rather than you alone;
[worker/README.md](../worker/README.md#the-gap-this-does-not-close) says what
Cloudflare sees.

## What does not work, and why

A relay holds a connection open to each side for as long as a transfer lasts,
and passes packets from one to the other in memory. `catdrop` connects to it by
upgrading an HTTPS connection to a protocol of its own (DERP), and finds direct
paths over UDP. A host has to allow all of that.

- **Vercel, Netlify and the like** run functions. They end a connection when a
  time limit is up, and two people may land on two instances that cannot see
  each other. Serving only the page from there gains nothing over the node
  that has to exist anyway.
- **Render, Railway, Heroku, and Cloudflare's proxy or Tunnel** in front of a
  node are HTTP proxies: they end TLS themselves, and are made to pass on
  WebSockets, not DERP. A browser might get through; `catdrop send` would not.
- **A machine at home** works if the ports above are forwarded to it and its
  address is public.
