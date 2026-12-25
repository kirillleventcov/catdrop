/**
 * Serves the catdrop web app.
 *
 * This exists because main.wasm does not fit anywhere simpler. It measures
 * 25.5 MiB, over Cloudflare Pages' 25 MiB per-file cap and far over a
 * Worker's own bundle limit, so the binary lives in R2 and everything else
 * ships with the Worker.
 *
 * The other reason is Content-Encoding. Pages will not serve zstd, and the
 * page cannot decompress the binary itself -- WebAssembly.instantiateStreaming
 * needs the browser to do it. Negotiating here turns a 25.5 MiB first load
 * into 5.1 MiB, which is the difference between usable and not.
 */

export interface Env {
  /** R2 bucket holding main.wasm, main.wasm.zst and main.wasm.gz. */
  WASM: R2Bucket;
  /** Static assets: index.html, main.js, styles.css, wasm_exec.js. */
  ASSETS: Fetcher;
  /**
   * The invitation broker (worker/ at the repository root), bound as a
   * service so /api/* is served from this origin.
   *
   * Same-origin is a protocol assumption, not a convenience: an invitation
   * link is <base>/i/<id>#<key>, and both the page and the CLI derive the
   * broker's API from that same <base>. Hosting the broker elsewhere would
   * mean a browser recipient loads the page here and then cannot reach
   * /api/i/<id>. Optional only so a deployment without a broker (direct
   * invitations pasted into the fragment) still works.
   */
  BROKER?: Fetcher;
}

/**
 * How long a browser may cache the wasm binary. The page asks for it as
 * /main.wasm?v=<hash>, so a new build has a new address, and what is at the
 * old one never changes. Asked for without, it is checked again every time.
 */
const WASM_CACHE = "public, max-age=31536000, immutable";
const WASM_NO_CACHE = "public, no-cache";

export default {
  async fetch(req: Request, env: Env): Promise<Response> {
    const url = new URL(req.url);

    if (url.pathname === "/main.wasm") {
      return serveWasm(req, env);
    }

    // The broker's API, proxied to the bound broker Worker so that the link
    // origin serves both the page and the API. Nothing is added or logged
    // on the way through.
    if (url.pathname === "/api/i" || url.pathname.startsWith("/api/i/")) {
      if (!env.BROKER) {
        return new Response(
          "this deployment has no broker bound; see web/README.md",
          { status: 503, headers: { "Cache-Control": "no-store" } },
        );
      }
      return env.BROKER.fetch(req);
    }

    // An invitation URL is /i/<id>; the id is meaningful only to the page, so
    // serve the app itself and let it read the path and the fragment. Ask for
    // "/", not "/index.html": the assets binding answers the latter with a
    // redirect to "/", and a browser following it would drop the /i/<id> path.
    if (/^\/i\/[A-Za-z0-9_-]{1,64}$/.test(url.pathname)) {
      return withSecurityHeaders(
        await env.ASSETS.fetch(new Request(new URL("/", url), req)),
      );
    }

    return withSecurityHeaders(await env.ASSETS.fetch(req));
  },
};

/** serveWasm returns the best encoding the client accepts. */
async function serveWasm(req: Request, env: Env): Promise<Response> {
  const accept = req.headers.get("Accept-Encoding") ?? "";

  const candidates: { key: string; encoding?: string }[] = [];
  if (accept.includes("zstd")) candidates.push({ key: "main.wasm.zst", encoding: "zstd" });
  if (accept.includes("gzip")) candidates.push({ key: "main.wasm.gz", encoding: "gzip" });
  candidates.push({ key: "main.wasm" });

  for (const c of candidates) {
    const obj = await env.WASM.get(c.key);
    if (!obj) continue;

    const headers = new Headers({
      // Set explicitly rather than sniffed: the stored object's key ends in
      // .zst or .gz, which would produce the wrong type.
      "Content-Type": "application/wasm",
      "Cache-Control": new URL(req.url).searchParams.get("v") ? WASM_CACHE : WASM_NO_CACHE,
      Vary: "Accept-Encoding",
    });
    if (c.encoding) headers.set("Content-Encoding", c.encoding);
    if (obj.httpEtag) headers.set("ETag", obj.httpEtag);

    // The stored object is already compressed. Without "manual" the runtime
    // would compress it again under the Content-Encoding set above.
    return new Response(obj.body, { headers, encodeBody: "manual" });
  }

  return new Response("main.wasm is not in the bucket; run 'bun run upload'", { status: 503 });
}

/**
 * withSecurityHeaders sets the headers the app depends on.
 *
 * The referrer policy is the load-bearing one: an invitation id sits in the
 * URL path, so any outbound request that carried a referrer would hand it to
 * a third party.
 */
function withSecurityHeaders(res: Response): Response {
  const out = new Response(res.body, res);
  out.headers.set("Referrer-Policy", "no-referrer");
  out.headers.set("X-Content-Type-Options", "nosniff");
  out.headers.set("X-Frame-Options", "DENY");
  out.headers.set(
    "Content-Security-Policy",
    [
      "default-src 'self'",
      // WebAssembly needs wasm-unsafe-eval; the Go runtime will not start
      // without it.
      "script-src 'self' 'wasm-unsafe-eval'",
      "style-src 'self'",
      // The relay is reached over WebSockets, and the broker over HTTPS.
      "connect-src 'self' https: wss:",
      "img-src 'self' data:",
      "object-src 'none'",
      "base-uri 'none'",
      "frame-ancestors 'none'",
    ].join("; "),
  );
  return out;
}
