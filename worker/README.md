# Broker

A Cloudflare Worker that delivers invitations without being able to read them.

Every [`catnode`](../deploy/node/README.md) runs a broker of its own, in
memory, speaking the same API, so you need this Worker only if you want
short links served from Cloudflare rather than from a node.

The sender encrypts the invitation under a random key, posts the ciphertext
here, and puts the key in the URL fragment. Browsers never transmit a fragment
to a server, so the broker holds ciphertext and an opaque id, and holding both
is not enough to recover anything.

## What it stores

Per invitation: the ciphertext, an expiry, a use counter, and a hash of the
token that authorises cancellation. That is all.

No sender address, no recipient address, no user agent, no referrer, no
timestamps beyond the expiry, and no listing endpoint — an id is 128 bits of
entropy and is the only way to reach an invitation.

## Why D1 and not KV

Burn-on-read has to be atomic, and KV has no compare-and-set: two simultaneous
fetches of a single-use invitation would both succeed. D1 does the decrement
and the read in one `UPDATE ... RETURNING` statement, which SQLite makes
atomic.

The trade-off is that expiry is not enforced by storage the way a KV TTL would
be. Every read filters on `expires_at`, so an expired invitation is never
served even if cleanup has not run, and an hourly cron purges the rows.

## Deploying

```sh
bun install
bunx wrangler d1 create catdrop            # put the id in wrangler.toml
bun run db:init
bunx wrangler secret put RATE_LIMIT_SALT # long and random
bun run deploy
```

Deploy this **before** the web app in `web/worker`, which binds to it by the
name `catdrop-broker` and proxies `/api/*` to it. Invitation links put the page
and the API on one origin (`<base>/i/<id>` and `<base>/api/i/<id>`), and
`catdrop` assumes the same, so `catdrop send --broker=...` (or
`catdrop config set broker ...`) is the web app's origin, not this Worker's
own `workers.dev` hostname. A CLI-only deployment with no web app
can use this Worker's own origin directly.

`RATE_LIMIT_SALT` is required. Without it the Worker **refuses all writes**
rather than running as open anonymous storage.

## Rate limiting without storing addresses

Rate limiting by IP and never writing an address anywhere durable are in
tension. The resolution: the counter key is an HMAC of the client address under
the server-side salt, bucketed into a short time window. The rows cannot be
linked back to an address without the salt, and they expire within minutes.
Rotating the salt resets all counters, which is harmless, and makes older rows
permanently unlinkable.

## The gap this does not close

`[observability] enabled = false` stops this Worker from writing request logs.
It does **not** stop Cloudflare's own edge logging, and nothing in a Worker can.
By default the platform sees both parties' IP addresses.

If that matters for your threat model, the broker is the wrong place to run it.
Use direct invitations (`catdrop send --broker=none`), which involve no broker at
all.

## API

| Method | Path | Behaviour |
|--------|------|-----------|
| POST | `/api/i` | Store ciphertext (`{c, ttl, max_uses}`), return `{id, delete_token, ttl}`. Rejects over 4 KB. `max_uses` is 1 to 100; `ttl` is in seconds and capped by `MAX_TTL_SECONDS`, a day unless set, and the reply says what was granted. |
| GET | `/api/i/:id` | Atomically consume one use and return the ciphertext. Deletes at zero. |
| DELETE | `/api/i/:id` | Cancel, authorised by `Authorization: Bearer <delete_token>`. |

Deleting stops anyone **new** from fetching the invitation. It does not revoke
the token inside it for anyone who already did.

## Tests

```sh
bun test
```

Covers burn-on-read atomicity, expiry enforcement ahead of cleanup, rate
limiting that never stores an address, fail-closed behaviour with no salt, and
that a consumed id is byte-for-byte indistinguishable from one that never
existed.
