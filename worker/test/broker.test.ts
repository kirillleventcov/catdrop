import { describe, expect, test, beforeEach } from "bun:test";
import { readFileSync } from "node:fs";
import worker, { b64urlEncode, b64urlDecode, timingSafeEqualHex } from "../src/index.ts";
import type { Env } from "../src/index.ts";
import { ShimD1 } from "./d1shim.ts";

const schema = readFileSync(`${import.meta.dir}/../schema.sql`, { encoding: "utf8" });

let env: Env;

beforeEach(() => {
  env = {
    DB: new ShimD1(schema) as unknown as D1Database,
    MAX_TTL_SECONDS: "86400",
    RATE_LIMIT_MAX: "20",
    RATE_LIMIT_WINDOW_SECONDS: "300",
    ALLOWED_ORIGIN: "*",
    RATE_LIMIT_SALT: "test-salt-not-secret",
  };
});

const CIPHERTEXT = b64urlEncode(new Uint8Array([1, 2, 3, 4, 5]));

function post(body: unknown, ip = "203.0.113.1"): Request {
  return new Request("https://catdrop.example/api/i", {
    method: "POST",
    headers: { "Content-Type": "application/json", "CF-Connecting-IP": ip },
    body: JSON.stringify(body),
  });
}

async function store(overrides: Record<string, unknown> = {}) {
  const res = await worker.fetch(
    post({ c: CIPHERTEXT, ttl: 3600, max_uses: 1, ...overrides }),
    env,
  );
  expect(res.status).toBe(200);
  return (await res.json()) as { id: string; delete_token: string };
}

function get(id: string): Request {
  return new Request(`https://catdrop.example/api/i/${id}`);
}

describe("POST /api/i", () => {
  test("stores a sealed invitation and returns an id and delete token", async () => {
    const { id, delete_token } = await store();
    // 128 bits of entropy, base64url, unpadded.
    expect(id).toMatch(/^[A-Za-z0-9_-]{22}$/);
    expect(delete_token.length).toBeGreaterThanOrEqual(43);
  });

  test("ids are unpredictable", async () => {
    const ids = new Set<string>();
    for (let i = 0; i < 20; i++) ids.add((await store()).id);
    expect(ids.size).toBe(20);
  });

  test("rejects a body over the cap", async () => {
    const res = await worker.fetch(
      post({ c: b64urlEncode(new Uint8Array(9000)) }),
      env,
    );
    expect(res.status).toBe(413);
  });

  test("rejects ciphertext over the 4 KB cap", async () => {
    const res = await worker.fetch(post({ c: b64urlEncode(new Uint8Array(5000)) }), env);
    expect([400, 413]).toContain(res.status);
  });

  test("rejects malformed JSON and missing ciphertext", async () => {
    const bad = new Request("https://catdrop.example/api/i", {
      method: "POST",
      headers: { "CF-Connecting-IP": "203.0.113.1" },
      body: "{not json",
    });
    expect((await worker.fetch(bad, env)).status).toBe(400);
    expect((await worker.fetch(post({ ttl: 60 }), env)).status).toBe(400);
  });

  test("clamps an over-long TTL rather than honouring it", async () => {
    const { id } = await store({ ttl: 999999999 });
    const row = (env.DB as unknown as ShimD1).db
      .query("SELECT expires_at FROM invites WHERE id = ?")
      .get(id) as { expires_at: number };
    const maxAllowed = Math.floor(Date.now() / 1000) + 86400 + 5;
    expect(row.expires_at).toBeLessThanOrEqual(maxAllowed);
  });

  test("says how long it will keep the invitation", async () => {
    const granted = async (ttl: unknown) => {
      const res = await worker.fetch(post({ c: CIPHERTEXT, ttl }), env);
      return ((await res.json()) as { ttl: number }).ttl;
    };
    expect(await granted(3600)).toBe(3600);
    expect(await granted(999999999)).toBe(86400);
  });

  test("refuses writes when no rate limit salt is configured", async () => {
    // Failing closed matters: without it the broker is open anonymous storage.
    const noSalt = { ...env, RATE_LIMIT_SALT: undefined };
    const res = await worker.fetch(post({ c: CIPHERTEXT }), noSalt);
    expect(res.status).toBe(429);
  });

  test("rate limits by source without storing the source", async () => {
    const ip = "198.51.100.7";
    let limited = false;
    for (let i = 0; i < 25; i++) {
      const res = await worker.fetch(post({ c: CIPHERTEXT }, ip), env);
      if (res.status === 429) {
        limited = true;
        break;
      }
    }
    expect(limited).toBe(true);

    // Whatever the counter rows hold, it must not be the address itself.
    const rows = (env.DB as unknown as ShimD1).db
      .query("SELECT key FROM ratelimit")
      .all() as { key: string }[];
    expect(rows.length).toBeGreaterThan(0);
    for (const r of rows) {
      expect(r.key).not.toContain(ip);
      expect(r.key).toMatch(/^[0-9a-f]{64}$/);
    }
  });

  test("a different source is not limited by another's counter", async () => {
    for (let i = 0; i < 21; i++) await worker.fetch(post({ c: CIPHERTEXT }, "198.51.100.8"), env);
    const other = await worker.fetch(post({ c: CIPHERTEXT }, "198.51.100.9"), env);
    expect(other.status).toBe(200);
  });
});

describe("GET /api/i/:id", () => {
  test("returns the exact ciphertext that was stored", async () => {
    const { id } = await store();
    const res = await worker.fetch(get(id), env);
    expect(res.status).toBe(200);
    const body = (await res.json()) as { c: string; uses_remaining: number };
    expect(Array.from(b64urlDecode(body.c))).toEqual([1, 2, 3, 4, 5]);
  });

  test("burns a single-use invitation: the second fetch is a 404", async () => {
    const { id } = await store({ max_uses: 1 });
    expect((await worker.fetch(get(id), env)).status).toBe(200);

    const second = await worker.fetch(get(id), env);
    expect(second.status).toBe(404);

    const row = (env.DB as unknown as ShimD1).db
      .query("SELECT id FROM invites WHERE id = ?")
      .get(id);
    expect(row).toBeNull();
  });

  test("honours max_uses above one", async () => {
    const { id } = await store({ max_uses: 3 });
    for (let i = 0; i < 3; i++) {
      expect((await worker.fetch(get(id), env)).status).toBe(200);
    }
    expect((await worker.fetch(get(id), env)).status).toBe(404);
  });

  test("does not serve an expired invitation, even before cleanup runs", async () => {
    const { id } = await store();
    (env.DB as unknown as ShimD1).db
      .query("UPDATE invites SET expires_at = ? WHERE id = ?")
      .run(Math.floor(Date.now() / 1000) - 1, id);

    expect((await worker.fetch(get(id), env)).status).toBe(404);
  });

  test("an unknown id is indistinguishable from a consumed one", async () => {
    const { id } = await store({ max_uses: 1 });
    await worker.fetch(get(id), env);

    const consumed = await worker.fetch(get(id), env);
    const never = await worker.fetch(get("AAAAAAAAAAAAAAAAAAAAAA"), env);
    expect(consumed.status).toBe(never.status);
    expect(await consumed.text()).toBe(await never.text());
  });

  test("responses are never cacheable", async () => {
    const { id } = await store();
    const res = await worker.fetch(get(id), env);
    expect(res.headers.get("Cache-Control")).toBe("no-store");
  });
});

describe("DELETE /api/i/:id", () => {
  function del(id: string, token: string | null): Request {
    return new Request(`https://catdrop.example/api/i/${id}`, {
      method: "DELETE",
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    });
  }

  test("cancels an invitation with the right token", async () => {
    const { id, delete_token } = await store();
    expect((await worker.fetch(del(id, delete_token), env)).status).toBe(200);
    expect((await worker.fetch(get(id), env)).status).toBe(404);
  });

  test("refuses a wrong or missing token", async () => {
    const { id } = await store();
    expect((await worker.fetch(del(id, null), env)).status).toBe(401);
    expect((await worker.fetch(del(id, "wrong-token"), env)).status).toBe(403);
    // The invitation must survive a failed cancellation.
    expect((await worker.fetch(get(id), env)).status).toBe(200);
  });
});

describe("surface", () => {
  test("there is no listing endpoint", async () => {
    for (const path of ["/api/i", "/api/i/", "/api", "/"]) {
      const res = await worker.fetch(new Request(`https://catdrop.example${path}`), env);
      expect(res.status).toBe(404);
    }
  });

  test("preflight is answered", async () => {
    const res = await worker.fetch(
      new Request("https://catdrop.example/api/i", { method: "OPTIONS" }),
      env,
    );
    expect(res.status).toBe(204);
    expect(res.headers.get("Access-Control-Allow-Origin")).toBe("*");
  });

  test("scheduled cleanup removes expired rows", async () => {
    const { id } = await store();
    const shim = env.DB as unknown as ShimD1;
    shim.db.query("UPDATE invites SET expires_at = ? WHERE id = ?").run(1, id);

    await worker.scheduled({} as ScheduledController, env);
    expect(shim.db.query("SELECT id FROM invites WHERE id = ?").get(id)).toBeNull();
  });
});

describe("helpers", () => {
  test("base64url round trips arbitrary bytes", () => {
    for (const len of [0, 1, 2, 3, 16, 255]) {
      const b = new Uint8Array(len);
      crypto.getRandomValues(b);
      expect(Array.from(b64urlDecode(b64urlEncode(b)))).toEqual(Array.from(b));
    }
  });

  test("base64url output is URL safe", () => {
    const b = new Uint8Array(256);
    for (let i = 0; i < 256; i++) b[i] = i;
    expect(b64urlEncode(b)).toMatch(/^[A-Za-z0-9_-]+$/);
  });

  test("hex comparison rejects differing values and lengths", () => {
    expect(timingSafeEqualHex("abcd", "abcd")).toBe(true);
    expect(timingSafeEqualHex("abcd", "abce")).toBe(false);
    expect(timingSafeEqualHex("abcd", "abcde")).toBe(false);
  });
});
