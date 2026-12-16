# Browser client

React plus tailcat compiled to WebAssembly. A recipient opens the invitation
link and downloads without installing anything.

There are two ways to serve it: from a [`catnode`](../deploy/node/README.md)
with `--web-dir=web/public`, which needs nothing but the build below, or as a
Cloudflare Worker, described under Deploying.

## Building

```sh
bun install
bun run build     # builds main.wasm, then bundles the app
```

`bun run build` runs `cmd/catdropwasmbuild`, which links only the tailscale.com
features the data plane needs, strips the binary, and writes `.zst` and `.gz`
variants alongside it.

## Size, measured

```
main.wasm        25.5 MiB
main.wasm.zst     5.1 MiB
main.wasm.gz      5.9 MiB
```

**This is over Cloudflare Pages' 25 MiB per-file cap**, and far over a Worker's
own bundle limit. So `main.wasm` lives in R2 and the Worker in `worker/` serves
it, negotiating `Content-Encoding` per request.

That negotiation is not optional polish. Pages will not serve zstd, and the
page cannot decompress the binary itself — `WebAssembly.instantiateStreaming`
needs the browser to do it. Getting this right is the difference between a
5.1 MiB and a 25.5 MiB first load.

## Deploying to Cloudflare

The page and the broker must share an origin. An invitation link is
`<base>/i/<id>#<key>`, and both this page and `catdrop` derive the broker's
API (`<base>/api/i/<id>`) from that same base. So this Worker proxies `/api/*`
to the broker through a service binding, and the broker has to exist first:

```sh
# 1. The broker, from worker/ at the repository root. See its README.
(cd ../worker && bun install && bun run deploy)

# 2. This Worker.
cd worker
bun install
bunx wrangler r2 bucket create catdrop-wasm
bun run upload      # main.wasm and its compressed variants
bun run deploy
```

Then point senders at the page's origin:
`catdrop config set broker https://catdrop.example`, or
`catdrop send --broker=https://catdrop.example` per transfer.

`public/.assetsignore` keeps `main.wasm` and its compressed variants out of
the static asset upload. Without it the deploy fails outright, because the
binary is over the per-file cap; with it, the binary is served from R2 as
described above.

## What the browser can and cannot do

**Relay-only.** The wasm build has no UDP and no WebRTC, so it cannot hole
punch. Every byte crosses the relay twice, and throughput is bounded by the
relay rather than by the two endpoints' links. It cannot use hops either, so
the relay, and the server the page came from, see the recipient's address.

**It still learns the sender's IP, unless the sender was private.** By
default the sender advertises its addresses to every peer over the relay,
unprompted. The browser cannot act on them but does receive them, so a
browser recipient does not mean the sender's address is hidden. Only the
sender's `--private` (or `--relay-only`) stops it.

**Streaming to disk on Chromium only.** Where `showSaveFilePicker` exists,
chunks are written straight to disk as they arrive and the write's backpressure
stalls the sender rather than the browser, so size is not bounded by memory.

Firefox and Safari have no such API. There the client accumulates in memory and
**refuses transfers over 512 MiB up front**, which is much better than dying at
90% with the tab out of memory and the invitation already consumed. Recheck
browser support before relaxing this.

**Persistent identity.** A key is generated on first load and kept in
`localStorage`. This is not just convenience: once a sender has locked its
allowlist to this browser, a reconnect presenting a different key is dropped
silently at the handshake, so a browser that regenerated its identity could
never resume — which is exactly when resuming matters.

**Reconnect and continue, within the tab.** If the connection drops mid
transfer, the page offers to reconnect and asks the sender only for the
chunks it does not have yet; files being written straight to disk keep their
handle across the reconnect. This works while the page stays open and the
sender is still running. It does not survive a reload: the browser has no
`.part` file to re-verify the way `catdrop` does. The resolved invitation is
kept in `sessionStorage` for the tab's lifetime, so an accidental reload does
not turn a used-up link into "gone", but the transfer itself starts over.

**Saying it has finished.** Once every file is saved and checked, or every
chosen file uploaded, the page sends a DONE frame. That is what tells the
sender this recipient has finished, so a sender serving one person stops
then, and the page's "done" message says the link stops working when the
sender's catdrop stops.

**Uploading from the browser.** When the invitation comes from
`catdrop inbox`, the page shows a file picker instead of a download button and
uploads each chosen file over the same tunnel.

**Several files, one gesture.** The file pickers need a user gesture, and the
first picker spends it, so every destination is chosen before any byte is
requested: one save dialog for a single file, one folder dialog for several.
Inside a chosen folder, names are made unique rather than overwriting.

**One stream.** Each `catdropDial` builds a whole client and runs its own
handshake. Two clients sharing an identity would collide on the sender's peer
map, which is keyed by node key, so the app keeps to one stream and multiplexes
inside the framing.

## Keeping the framing in sync

`src/wire.ts` mirrors `internal/wire` in Go. Both are checked against
`testdata/wire-vectors.json`, so a change to one alone fails a test rather than
the first cross-client transfer.

```sh
bun test
```
