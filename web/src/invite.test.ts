import { afterEach, describe, expect, test } from "bun:test";
import { xchacha20poly1305 } from "@noble/ciphers/chacha";
import {
  type Payload,
  decodeDirect,
  encodeDirect,
  fetchInvite,
  inviteIdFromPath,
  openInvite,
  parseFragmentKey,
  readInvitation,
} from "./invite.ts";
import { bytesToBase64Url } from "./wire.ts";

const HERE = "https://drop.example/";
const key = new Uint8Array(32).fill(7);
const fragment = bytesToBase64Url(key);
const payload: Payload = { v: 1, token: "tok", session_secret: "c2VjcmV0", port: 41000, hint: "two files" };

function seal(p: object, k = key): Uint8Array {
  const nonce = new Uint8Array(24).fill(9);
  const ct = xchacha20poly1305(k, nonce).encrypt(new TextEncoder().encode(JSON.stringify(p)));
  return new Uint8Array([...nonce, ...ct]);
}

const titleOf = (f: () => unknown): string => {
  try {
    f();
  } catch (e) {
    return (e as { title?: string }).title ?? `not a Problem: ${e}`;
  }
  return "nothing thrown";
};

describe("readInvitation", () => {
  const link = `https://node.example/i/abc_-9#${fragment}`;
  const direct = encodeDirect(payload);

  test("finds a link, wherever it stands", () => {
    for (const s of [
      link,
      `  ${link}\n`,
      `catdrop get '${link}'`,
      `Here you are: ${link}.`,
      `(${link})`,
      `<${link}>`,
      `${link}, and hurry!`,
    ]) {
      expect(readInvitation(s, HERE)?.href).toBe(link);
    }
  });

  test("finds a direct invitation, and opens it on this site", () => {
    for (const s of [direct, `catdrop get ${direct}`, `"${direct}"`, `${direct}.`]) {
      expect(readInvitation(s, HERE)?.href).toBe(`${HERE}#${direct}`);
    }
    expect(readInvitation(`https://node.example/#${direct}`, HERE)?.href).toBe(`https://node.example/#${direct}`);
  });

  test("is not taken in by other text", () => {
    for (const s of ["", "hello", "https://example.com/", "https://example.com/i/", "http://", "catdrop get"]) {
      expect(readInvitation(s, HERE)).toBeNull();
    }
  });
});

describe("a sealed invitation", () => {
  test("opens with the key in the link", () => {
    expect(openInvite(parseFragmentKey(`#${fragment}`), seal(payload))).toEqual(payload);
  });

  test("a link that lost its end is said to be incomplete", () => {
    for (const f of ["", "#", `#${fragment.slice(0, -3)}`, "#not base64!"]) {
      expect(titleOf(() => parseFragmentKey(f))).toBe("This invitation is incomplete");
    }
  });

  test("does not open with another key, or once it was changed", () => {
    expect(titleOf(() => openInvite(new Uint8Array(32), seal(payload)))).toBe("This invitation is incomplete");
    const changed = seal(payload);
    changed[30] ^= 1;
    expect(titleOf(() => openInvite(key, changed))).toBe("This invitation is incomplete");
    expect(titleOf(() => openInvite(key, new Uint8Array(24)))).toBe("This invitation is damaged");
  });

  test("says so when it is from a version it does not know", () => {
    expect(titleOf(() => openInvite(key, seal({ ...payload, v: 2 })))).toBe("This invitation is from another version");
    expect(titleOf(() => openInvite(key, seal({ v: 1 })))).toBe("This invitation is damaged");
  });
});

describe("a direct invitation", () => {
  test("comes back as it was made", () => {
    expect(decodeDirect(encodeDirect({ ...payload, hint: "ネコ" }))).toEqual({ ...payload, hint: "ネコ" });
  });
  test("cut short, is said to be incomplete", () => {
    expect(titleOf(() => decodeDirect(encodeDirect(payload).slice(0, -9)))).toBe("This invitation is incomplete");
  });
});

describe("fetchInvite", () => {
  const real = globalThis.fetch;
  afterEach(() => {
    globalThis.fetch = real;
  });
  const answer = (f: () => Promise<Response>) => {
    globalThis.fetch = f as unknown as typeof fetch;
  };

  test("tells what is gone for good from what may work in a moment", async () => {
    answer(async () => new Response("", { status: 404 }));
    await expect(fetchInvite(HERE, "x")).rejects.toMatchObject({ title: "This invitation is no longer here", retry: false });
    answer(async () => new Response("", { status: 503 }));
    await expect(fetchInvite(HERE, "x")).rejects.toMatchObject({ retry: true, message: expect.stringContaining("503") });
    answer(async () => {
      throw new TypeError("fetch failed");
    });
    await expect(fetchInvite(HERE, "x")).rejects.toMatchObject({ retry: true });
  });
});

test("inviteIdFromPath", () => {
  expect(inviteIdFromPath("/i/abc_-9")).toBe("abc_-9");
  expect(inviteIdFromPath("/i/")).toBeNull();
  expect(inviteIdFromPath("/")).toBeNull();
  expect(inviteIdFromPath("/i/a/b")).toBeNull();
});
