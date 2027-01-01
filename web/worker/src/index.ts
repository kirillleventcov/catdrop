/**
 * The catdrop web app and the invitation broker, in one Worker.
 *
 * They share an origin because the protocol assumes it: an invitation link is
 * <base>/i/<id>#<key>, and both the page and the CLI derive the broker's API
 * from that same <base>.
 *
 * The Worker is in front of the static files for two reasons: the security
 * headers, and main.wasm. That is over the 25 MiB a static file may be, but
 * compressed it is not, so only main.wasm.gz is uploaded. The page cannot
 * decompress it itself -- WebAssembly.instantiateStreaming needs the browser
 * to do it -- so it is served here with the Content-Encoding it has.
 */

import broker, { type Env as BrokerEnv } from "../../../worker/src/index.ts";

export interface Env extends BrokerEnv {
  /** index.html, main.js, styles.css, wasm_exec.js, main.wasm.gz. */
  ASSETS: Fetcher;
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

    if (url.pathname === "/api/i" || url.pathname.startsWith("/api/i/")) {
      return broker.fetch(req, env);
    }

    // Only /main.wasm serves this, with the headers it needs.
    if (url.pathname === "/main.wasm.gz") {
      return withSecurityHeaders(new Response("not found", { status: 404 }));
    }

    // An invitation URL is /i/<id>; the id is meaningful only to the page, so
    // serve the app itself and let it read the path and the fragment. Ask for
    // "/", not "/index.html": the assets binding answers the latter with a
    // redirect to "/", and a browser following it would drop the /i/<id> path.
    if (/^\/i\/[A-Za-z0-9_-]{1,64}$/.test(url.pathname)) {
      return withSecurityHeaders(
        await env.ASSETS.fetch(new Request(new URL("/", url).href, req)),
      );
    }

    return withSecurityHeaders(await env.ASSETS.fetch(req));
  },

  scheduled: broker.scheduled,
};

/**
 * serveWasm serves main.wasm from its gzip form.
 *
 * Not from main.wasm.zst, though it is smaller: Cloudflare replaces the
 * request's Accept-Encoding with "br, gzip" and decompresses for the rare
 * client that takes neither.
 */
async function serveWasm(req: Request, env: Env): Promise<Response> {
  const stored = await env.ASSETS.fetch(new URL("/main.wasm.gz", req.url).href);
  if (!stored.ok) {
    return new Response("main.wasm is not deployed; run 'make web', then deploy again", {
      status: 503,
      headers: { "Cache-Control": "no-store" },
    });
  }
  return new Response(stored.body, {
    headers: {
      // Set explicitly rather than sniffed: the file's name ends in .gz,
      // which would produce the wrong type.
      "Content-Type": "application/wasm",
      "Content-Encoding": "gzip",
      "Cache-Control": new URL(req.url).searchParams.get("v") ? WASM_CACHE : WASM_NO_CACHE,
      "Referrer-Policy": "no-referrer",
      "X-Content-Type-Options": "nosniff",
      Vary: "Accept-Encoding",
    },
    // The file is already compressed. Without "manual" the runtime would
    // compress it again under the Content-Encoding set above.
    encodeBody: "manual",
  });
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
