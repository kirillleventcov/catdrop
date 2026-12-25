/**
 * Opening a sealed invitation in the browser.
 *
 * The key lives in the URL fragment, which browsers never send to a server.
 * So the page fetches ciphertext the broker cannot read, and decrypts it
 * locally with a key the broker has never seen.
 */
import { xchacha20poly1305 } from "@noble/ciphers/chacha";
import { Problem } from "./problem.ts";
import { base64ToBytes, bytesToBase64Url } from "./wire.ts";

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

/** incomplete is a link or string that lost part of itself on the way. */
function incomplete(what: string): Problem {
  return new Problem("This invitation is incomplete", what, false);
}

const SHORT_LINK =
  "Part of the link is missing. It has to include everything after the #, so copy the whole of it again, or ask for it again.";
const SHORT_DIRECT =
  "It was cut short in copying. Copy all of it, from catdrop1_ to its last character, or ask for it again.";

/** parseFragmentKey reads the 256-bit key from a URL fragment. */
export function parseFragmentKey(fragment: string): Uint8Array {
  let key: Uint8Array;
  try {
    key = base64ToBytes(fragment.replace(/^#/, "").trim());
  } catch {
    throw incomplete(SHORT_LINK);
  }
  if (key.length !== KEY_SIZE) throw incomplete(SHORT_LINK);
  return key;
}

/** inviteIdFromPath extracts the invitation id from a /i/<id> path. */
export function inviteIdFromPath(pathname: string): string | null {
  return pathname.match(/\/i\/([A-Za-z0-9_-]{1,64})$/)?.[1] ?? null;
}

/**
 * readInvitation finds the invitation in something pasted: a link, a
 * catdrop1_ string, or a message or command with one of them in it. It
 * returns the address on this site or another that opens it, or null.
 */
export function readInvitation(text: string, here: string): URL | null {
  // A link at the end of a sentence has the sentence's full stop after it.
  const link = text.match(/https?:\/\/[^\s'"<>]+/)?.[0].replace(/[.,;:!?)\]}]+$/, "");
  if (link && URL.canParse(link)) {
    const u = new URL(link);
    if (inviteIdFromPath(u.pathname) || isDirect(u.hash.slice(1))) return u;
  }
  const direct = text.match(/catdrop1_[A-Za-z0-9_-]+/)?.[0];
  return direct ? new URL(`/#${direct}`, here) : null;
}

/** openInvite decrypts a sealed invitation. */
export function openInvite(key: Uint8Array, sealed: Uint8Array): Payload {
  if (sealed.length <= NONCE_SIZE) throw damaged();
  const nonce = sealed.slice(0, NONCE_SIZE);
  const ct = sealed.slice(NONCE_SIZE);

  let plain: Uint8Array;
  try {
    plain = xchacha20poly1305(key, nonce).decrypt(ct);
  } catch {
    // A wrong key and a tampered ciphertext are indistinguishable here, and
    // both mean the same thing to the person holding the link.
    throw incomplete(SHORT_LINK);
  }
  return checkPayload(plain);
}

function damaged(): Problem {
  return new Problem("This invitation is damaged", "It cannot be read. Ask the sender for a new one.", false);
}

function checkPayload(plain: Uint8Array): Payload {
  let p: Payload;
  try {
    p = JSON.parse(new TextDecoder().decode(plain)) as Payload;
  } catch {
    throw damaged();
  }
  if (p.v !== INVITE_VERSION) {
    throw new Problem(
      "This invitation is from another version",
      "It was made by a version of catdrop that this page does not understand. Open it with the catdrop program instead.",
      false,
    );
  }
  if (!p.token || !p.port) throw damaged();
  return p;
}

/** fetchInvite retrieves a sealed invitation, consuming one of its uses. */
export async function fetchInvite(brokerBase: string, id: string): Promise<Uint8Array> {
  let res: Response;
  try {
    res = await fetch(`${brokerBase.replace(/\/$/, "")}/api/i/${id}`, {
      // The broker keeps nothing about who asks, so there is nothing to send.
      credentials: "omit",
      referrerPolicy: "no-referrer",
    });
  } catch {
    throw new Problem(
      "The invitation could not be fetched",
      "This site did not answer. Check your connection, then try again.",
      true,
    );
  }
  if (res.status === 404) {
    throw new Problem(
      "This invitation is no longer here",
      "It has expired, or as many people as it was made for have already opened it. Ask the sender for a new one.",
      false,
    );
  }
  if (!res.ok) {
    throw new Problem(
      "The invitation could not be fetched",
      `This site answered with an error (${res.status}). Wait a moment, then try again.`,
      true,
    );
  }
  try {
    return base64ToBytes(((await res.json()) as { c: string }).c);
  } catch {
    throw damaged();
  }
}

/** decodeSecret parses the session secret from an invitation payload. */
export function decodeSecret(s: string): Uint8Array {
  const b = base64ToBytes(s);
  if (b.length !== 32) throw damaged();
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
  let plain: Uint8Array;
  try {
    plain = base64ToBytes(s.trim().slice(DIRECT_PREFIX.length));
    JSON.parse(new TextDecoder().decode(plain));
  } catch {
    throw incomplete(SHORT_DIRECT);
  }
  return checkPayload(plain);
}

/**
 * encodeDirect writes an opened invitation as a string that needs no broker.
 * Opening a link may have used it up; this still works in another program.
 */
export function encodeDirect(p: Payload): string {
  return DIRECT_PREFIX + bytesToBase64Url(new TextEncoder().encode(JSON.stringify(p)));
}
