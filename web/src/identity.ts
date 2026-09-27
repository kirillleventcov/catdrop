/**
 * This browser's persistent client identity.
 *
 * It is generated on first load and kept, rather than minted per transfer.
 * Once a sender has locked its allowlist to this browser, a reconnect
 * presenting a different key is dropped silently at the handshake -- so a
 * browser that regenerated its identity could never resume an interrupted
 * transfer, which is exactly when resuming matters.
 */
import { newIdentity } from "./wasm.ts";

const STORAGE_KEY = "catdrop.identity.v1";

export interface Identity {
  privateKey: string;
  /** Base64 of the raw 32 key bytes, as a HELLO frame carries it. */
  publicKey: string;
}

/** loadIdentity returns this browser's identity, creating it on first use. */
export async function loadIdentity(): Promise<Identity> {
  const stored = readStored();
  if (stored) return stored;

  const id = await newIdentity();
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(id));
  } catch {
    // Private browsing, or storage denied. The transfer still works; it just
    // cannot be resumed after a reload, because the sender will not recognise
    // the new identity.
    console.warn("catdrop: could not persist this browser's identity; resume will not work.");
  }
  return id;
}

function readStored(): Identity | null {
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (!raw) return null;
    const id = JSON.parse(raw) as Identity;
    if (typeof id.privateKey === "string" && typeof id.publicKey === "string") return id;
  } catch {
    /* unreadable or unparseable: fall through and mint a new one */
  }
  return null;
}

/** forgetIdentity discards the stored identity. */
export function forgetIdentity(): void {
  try {
    localStorage.removeItem(STORAGE_KEY);
  } catch {
    /* nothing to do */
  }
}
