/**
 * catdrop's invitation broker.
 *
 * It delivers an invitation from sender to recipient without being able to
 * read it. What it stores is a blob encrypted under a key that only ever
 * travels in a URL fragment, which browsers do not transmit to servers. The
 * broker therefore holds ciphertext and an opaque id, and holding both is not
 * enough to recover anything.
 *
 * It is on the control path for delivery of the invitation only. File data
 * never touches it.
 *
 * What it deliberately does not store: sender address, recipient address,
 * user agent, referrer, or any timestamp beyond the invitation's expiry.
 */

export interface Env {
  DB: D1Database;
  MAX_TTL_SECONDS: string;
  RATE_LIMIT_MAX: string;
  RATE_LIMIT_WINDOW_SECONDS: string;
  ALLOWED_ORIGIN: string;
  RATE_LIMIT_SALT?: string;
}

/** Maximum sealed invitation size. Matches internal/invite's own cap. */
const MAX_CIPHERTEXT = 4 * 1024;

/** Maximum request body, leaving room for base64 expansion and JSON framing. */
const MAX_BODY = 8 * 1024;

/** Minimum invitation lifetime. */
const MIN_TTL_SECONDS = 60;

const enc = new TextEncoder();

export default {
  async fetch(req: Request, env: Env): Promise<Response> {
    const url = new URL(req.url);

    if (req.method === "OPTIONS") {
      return new Response(null, { status: 204, headers: corsHeaders(env) });
    }

    try {
      if (url.pathname === "/api/i" && req.method === "POST") {
        return await handlePut(req, env);
      }
      const m = url.pathname.match(/^\/api\/i\/([A-Za-z0-9_-]{1,64})$/);
      if (m) {
        if (req.method === "GET") return await handleGet(env, m[1]);
        if (req.method === "DELETE") return await handleDelete(req, env, m[1]);
      }
      // There is no listing endpoint, by design. An id is 128 bits of
      // entropy and is the only way to reach an invitation.
      return err(env, 404, "not found");
    } catch (e) {
      // Never echo an internal error back: it would be the one channel that
      // reports on stored data.
      console.error("broker error:", e instanceof Error ? e.message : String(e));
      return err(env, 500, "internal error");
    }
  },

  /** Purge expired rows. Expiry is enforced on read too, so this is hygiene. */
  async scheduled(_event: ScheduledController, env: Env): Promise<void> {
    const now = nowSeconds();
    await env.DB.batch([
      env.DB.prepare("DELETE FROM invites WHERE expires_at <= ?").bind(now),
      env.DB.prepare("DELETE FROM ratelimit WHERE expires_at <= ?").bind(now),
    ]);
  },
};

/** POST /api/i — store a sealed invitation. */
async function handlePut(req: Request, env: Env): Promise<Response> {
  if (!(await underRateLimit(req, env))) {
    // Without this the broker is free anonymous storage for anyone.
    return err(env, 429, "too many requests");
  }

  const body = await readBounded(req);
  if (body === null) return err(env, 413, "body too large");

  let parsed: { c?: unknown; ttl?: unknown; max_uses?: unknown };
  try {
    parsed = JSON.parse(body);
  } catch {
    return err(env, 400, "malformed JSON");
  }

  if (typeof parsed.c !== "string") return err(env, 400, "missing ciphertext");
  let ciphertext: Uint8Array;
  try {
    ciphertext = b64urlDecode(parsed.c);
  } catch {
    return err(env, 400, "malformed ciphertext");
  }
  if (ciphertext.length === 0 || ciphertext.length > MAX_CIPHERTEXT) {
    return err(env, 400, `ciphertext must be 1..${MAX_CIPHERTEXT} bytes`);
  }

  const maxTTL = intVar(env.MAX_TTL_SECONDS, 86400);
  const ttl = clampInt(parsed.ttl, MIN_TTL_SECONDS, maxTTL, 3600);
  const maxUses = clampInt(parsed.max_uses, 1, 100, 1);

  const id = b64urlEncode(randomBytes(16)); // 128 bits
  const deleteToken = b64urlEncode(randomBytes(32));
  const deleteHash = await sha256Hex(deleteToken);
  const expiresAt = nowSeconds() + ttl;

  await env.DB.prepare(
    `INSERT INTO invites (id, ciphertext, expires_at, uses_remaining, delete_hash)
     VALUES (?, ?, ?, ?, ?)`,
  )
    .bind(id, ciphertext, expiresAt, maxUses, deleteHash)
    .run();

  // The lifetime granted, which may be shorter than the one asked for: a
  // sender that is told can hand out something that lasts, and one that is
  // not promises its recipient a link that dies early.
  return json(env, 200, { id, delete_token: deleteToken, ttl });
}

/**
 * GET /api/i/:id — fetch a sealed invitation, consuming one use.
 *
 * The decrement and the read are one statement, so two simultaneous fetches
 * of a single-use invitation cannot both succeed. That atomicity is why this
 * is D1 and not KV: KV has no compare-and-set, so burn-on-read on KV is a
 * race, and the burn is the whole point.
 */
async function handleGet(env: Env, id: string): Promise<Response> {
  const now = nowSeconds();
  const row = await env.DB.prepare(
    `UPDATE invites
        SET uses_remaining = uses_remaining - 1
      WHERE id = ? AND uses_remaining > 0 AND expires_at > ?
      RETURNING ciphertext, uses_remaining`,
  )
    .bind(id, now)
    .first<{ ciphertext: ArrayBuffer | Uint8Array; uses_remaining: number }>();

  if (!row) {
    // Expired, already consumed, or never existed. One answer for all three:
    // distinguishing them would confirm that an id was once valid.
    return err(env, 404, "not found");
  }

  if (row.uses_remaining <= 0) {
    await env.DB.prepare("DELETE FROM invites WHERE id = ?").bind(id).run();
  }

  const bytes =
    row.ciphertext instanceof Uint8Array
      ? row.ciphertext
      : new Uint8Array(row.ciphertext);

  return json(env, 200, {
    c: b64urlEncode(bytes),
    uses_remaining: row.uses_remaining,
  });
}

/**
 * DELETE /api/i/:id — cancel an invitation.
 *
 * This stops anyone new from fetching the invitation. It does NOT revoke the
 * tailcat token inside it: a recipient who already fetched it keeps a working
 * capability until the sender's process exits. The sender's UI has to say so.
 */
async function handleDelete(req: Request, env: Env, id: string): Promise<Response> {
  const auth = req.headers.get("Authorization") ?? "";
  const token = auth.startsWith("Bearer ") ? auth.slice(7) : "";
  if (!token) return err(env, 401, "missing delete token");

  const row = await env.DB.prepare("SELECT delete_hash FROM invites WHERE id = ?")
    .bind(id)
    .first<{ delete_hash: string }>();
  if (!row) return err(env, 404, "not found");

  const given = await sha256Hex(token);
  if (!timingSafeEqualHex(given, row.delete_hash)) {
    return err(env, 403, "wrong delete token");
  }

  await env.DB.prepare("DELETE FROM invites WHERE id = ?").bind(id).run();
  return json(env, 200, { deleted: true });
}

/**
 * underRateLimit counts requests per source without storing the source.
 *
 * The counter key is an HMAC of the client address under a server-side salt,
 * bucketed by time window. That resolves the tension between "rate limit by
 * IP" and "never write an address anywhere durable": the rows cannot be
 * linked back to an address without the salt, and they expire within minutes.
 *
 * With no salt configured it fails closed and refuses writes, rather than
 * silently running an open relay for anonymous storage.
 */
async function underRateLimit(req: Request, env: Env): Promise<boolean> {
  const salt = env.RATE_LIMIT_SALT;
  if (!salt) {
    console.error("RATE_LIMIT_SALT is not set; refusing writes. Run: wrangler secret put RATE_LIMIT_SALT");
    return false;
  }
  const max = intVar(env.RATE_LIMIT_MAX, 20);
  const window = intVar(env.RATE_LIMIT_WINDOW_SECONDS, 300);

  const ip = req.headers.get("CF-Connecting-IP") ?? "unknown";
  const bucket = Math.floor(nowSeconds() / window);
  const key = await hmacHex(salt, `${ip}|${bucket}`);
  const expiresAt = (bucket + 1) * window;

  const row = await env.DB.prepare(
    `INSERT INTO ratelimit (key, count, expires_at) VALUES (?, 1, ?)
     ON CONFLICT(key) DO UPDATE SET count = count + 1
     RETURNING count`,
  )
    .bind(key, expiresAt)
    .first<{ count: number }>();

  return (row?.count ?? 0) <= max;
}

/** readBounded reads at most MAX_BODY bytes, returning null if exceeded. */
async function readBounded(req: Request): Promise<string | null> {
  const declared = req.headers.get("Content-Length");
  if (declared && Number(declared) > MAX_BODY) return null;

  const buf = await req.arrayBuffer();
  if (buf.byteLength > MAX_BODY) return null;
  return new TextDecoder().decode(buf);
}

function corsHeaders(env: Env): Record<string, string> {
  return {
    "Access-Control-Allow-Origin": env.ALLOWED_ORIGIN || "*",
    "Access-Control-Allow-Methods": "GET, POST, DELETE, OPTIONS",
    "Access-Control-Allow-Headers": "Content-Type, Authorization",
    "Access-Control-Max-Age": "86400",
  };
}

function json(env: Env, status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "Content-Type": "application/json",
      // Nothing here should ever be cached: a burned invitation must not be
      // served again from an intermediary.
      "Cache-Control": "no-store",
      "Referrer-Policy": "no-referrer",
      ...corsHeaders(env),
    },
  });
}

function err(env: Env, status: number, message: string): Response {
  return json(env, status, { error: message });
}

function nowSeconds(): number {
  return Math.floor(Date.now() / 1000);
}

function intVar(v: string | undefined, fallback: number): number {
  const n = Number(v);
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : fallback;
}

function clampInt(v: unknown, lo: number, hi: number, fallback: number): number {
  const n = Number(v);
  if (!Number.isFinite(n)) return fallback;
  return Math.min(hi, Math.max(lo, Math.floor(n)));
}

function randomBytes(n: number): Uint8Array {
  const b = new Uint8Array(n);
  crypto.getRandomValues(b);
  return b;
}

export function b64urlEncode(b: Uint8Array): string {
  let s = "";
  for (const byte of b) s += String.fromCharCode(byte);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export function b64urlDecode(s: string): Uint8Array {
  const norm = s.replace(/-/g, "+").replace(/_/g, "/");
  const padded = norm + "=".repeat((4 - (norm.length % 4)) % 4);
  const bin = atob(padded);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function hex(b: ArrayBuffer): string {
  return [...new Uint8Array(b)].map((x) => x.toString(16).padStart(2, "0")).join("");
}

async function sha256Hex(s: string): Promise<string> {
  return hex(await crypto.subtle.digest("SHA-256", enc.encode(s)));
}

async function hmacHex(secret: string, msg: string): Promise<string> {
  const key = await crypto.subtle.importKey(
    "raw",
    enc.encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  return hex(await crypto.subtle.sign("HMAC", key, enc.encode(msg)));
}

/**
 * timingSafeEqualHex compares two hex strings without leaking, through timing,
 * how many leading characters matched.
 */
export function timingSafeEqualHex(a: string, b: string): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a.charCodeAt(i) ^ b.charCodeAt(i);
  return diff === 0;
}
