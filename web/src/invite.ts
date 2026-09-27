/**
 * Opening a sealed invitation in the browser.
 *
 * The key lives in the URL fragment, which browsers never send to a server.
 * So the page fetches ciphertext the broker cannot read, and decrypts it
 * locally with a key the broker has never seen.
 */
import { xchacha20poly1305 } from "@noble/ciphers/chacha";
import { base64ToBytes } from "./wire.ts";

export const INVITE_VERSION = 1;
export const KEY_SIZE = 32;
export const NONCE_SIZE = 24;

export interface Payload {
  v: number;
  token: string;
  session_secret: string;
  port: number;
  hint?: string;
  /**
   * Set when the sender admits only recipient keys given in advance. It
   * matters to a CLI recipient behind a proxy, which otherwise presents a key
   * derived for the invitation; the browser always presents its own key.
   */
  allowlisted?: boolean;
}

/** parseFragmentKey reads the 256-bit key from a URL fragment. */
export function parseFragmentKey(fragment: string): Uint8Array {
  const raw = fragment.replace(/^#/, "").trim();
  if (!raw) {
    throw new Error(
      "This link is missing its key. Copy the whole link, including everything after the '#'.",
    );
  }
  let key: Uint8Array;
  try {
    key = base64ToBytes(raw);
  } catch {
    throw new Error("This link's key is malformed.");
  }
  if (key.length !== KEY_SIZE) {
    throw new Error(`This link's key is ${key.length} bytes, expected ${KEY_SIZE}.`);
  }
  return key;
}

/** inviteIdFromPath extracts the invitation id from a /i/<id> path. */
export function inviteIdFromPath(pathname: string): string {
  const m = pathname.match(/\/i\/([A-Za-z0-9_-]{1,64})$/);
  if (!m) throw new Error("This is not a catdrop invitation link.");
  return m[1];
}

/** openInvite decrypts a sealed invitation. */
export function openInvite(key: Uint8Array, sealed: Uint8Array): Payload {
  if (sealed.length <= NONCE_SIZE) {
    throw new Error("This invitation is truncated.");
  }
  const nonce = sealed.slice(0, NONCE_SIZE);
  const ct = sealed.slice(NONCE_SIZE);

  let plain: Uint8Array;
  try {
    plain = xchacha20poly1305(key, nonce).decrypt(ct);
  } catch {
    // A wrong key and a tampered ciphertext are indistinguishable here, and
    // both mean the same thing to the person holding the link.
    throw new Error("Could not open this invitation. The link may be incomplete or corrupted.");
  }

  const p = JSON.parse(new TextDecoder().decode(plain)) as Payload;
  if (p.v !== INVITE_VERSION) {
    throw new Error(`This invitation uses version ${p.v}; this page understands ${INVITE_VERSION}.`);
  }
  if (!p.token || !p.port) throw new Error("This invitation is incomplete.");
  return p;
}

/** fetchInvite retrieves a sealed invitation, consuming one of its uses. */
export async function fetchInvite(brokerBase: string, id: string): Promise<Uint8Array> {
  const res = await fetch(`${brokerBase.replace(/\/$/, "")}/api/i/${id}`, {
    // The broker keeps nothing about who asks, so there is nothing to send.
    credentials: "omit",
    referrerPolicy: "no-referrer",
  });
  if (res.status === 404) {
    throw new Error(
      "This invitation is gone. It expired, or it had already been opened once.",
    );
  }
  if (!res.ok) {
    throw new Error(`The broker returned ${res.status}.`);
  }
  const body = (await res.json()) as { c: string };
  return base64ToBytes(body.c);
}

/** decodeSecret parses the session secret from an invitation payload. */
export function decodeSecret(s: string): Uint8Array {
  const b = base64ToBytes(s);
  if (b.length !== 32) {
    throw new Error(`Session secret is ${b.length} bytes, expected 32.`);
  }
  return b;
}

/**
 * DIRECT_PREFIX marks a direct invitation, handed over by the sender instead
 * of stored at a broker.
 */
export const DIRECT_PREFIX = "catdrop1_";

export function isDirect(s: string): boolean {
  return s.trim().startsWith(DIRECT_PREFIX);
}

export function decodeDirect(s: string): Payload {
  const b = base64ToBytes(s.trim().slice(DIRECT_PREFIX.length));
  const p = JSON.parse(new TextDecoder().decode(b)) as Payload;
  if (p.v !== INVITE_VERSION) {
    throw new Error(`This invitation uses version ${p.v}; this page understands ${INVITE_VERSION}.`);
  }
  if (!p.token || !p.port) throw new Error("This invitation is incomplete.");
  return p;
}
