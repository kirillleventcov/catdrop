/**
 * Loading catdrop's WebAssembly client.
 *
 * The binary is tens of megabytes uncompressed, so it must be served with
 * Content-Encoding negotiation; the browser then decompresses it as it
 * streams. See web/README.md for why that rules out some hosting options.
 */
import { Problem } from "./problem.ts";
import type { Stream } from "./wire.ts";

interface DialOptions {
  token: string;
  port: number;
  privateKey?: string;
  timeout?: number;
  signal?: AbortSignal;
  verbose?: boolean;
}

declare global {
  // eslint-disable-next-line no-var
  var Go: new () => {
    importObject: WebAssembly.Imports;
    run(instance: WebAssembly.Instance): Promise<void>;
  };
  // eslint-disable-next-line no-var
  var onCatdropReady: (() => void) | undefined;
  // eslint-disable-next-line no-var
  var catdropNewIdentity: (() => { privateKey: string; publicKey: string }) | undefined;
  // eslint-disable-next-line no-var
  var catdropDial: ((opts: DialOptions) => Promise<Stream>) | undefined;
}

/**
 * Set by build.ts: the hash and the uncompressed size of the main.wasm that
 * this bundle was built beside.
 *
 * The hash goes in the address, which is what lets a server have it cached
 * forever: a new build is a new address, so no browser runs yesterday's
 * client under today's page.
 */
declare const WASM_HASH: string | undefined;
declare const WASM_SIZE: number | undefined;
const hash = typeof WASM_HASH === "undefined" ? "" : WASM_HASH;
const size = typeof WASM_SIZE === "undefined" ? 0 : WASM_SIZE;

let ready: Promise<void> | undefined;
let listeners = new Set<(share: number) => void>();
let share = 0;

/**
 * loadWasm starts the client, at most once per page. onLoad hears how much
 * of it has arrived, from 0 to 1. After a failure the next call tries again.
 */
export function loadWasm(onLoad?: (share: number) => void): Promise<void> {
  if (onLoad) {
    listeners.add(onLoad);
    onLoad(share);
  }
  ready ??= start().then(
    () => void (listeners = new Set()),
    (e) => {
      console.error("catdrop: the client did not start:", e);
      ready = undefined;
      share = 0;
      throw new Problem(
        "The page could not finish loading",
        "It needs a few megabytes more from this site, and did not get them. Check your connection, then try again.",
        true,
      );
    },
  );
  return ready;
}

async function start(): Promise<void> {
  if (!globalThis.Go) await loadScript("/wasm_exec.js");
  const go = new globalThis.Go();
  const started = new Promise<void>((resolve) => {
    globalThis.onCatdropReady = resolve;
  });

  const res = await fetch(hash ? `/main.wasm?v=${hash}` : "/main.wasm");
  if (!res.ok || !res.body) throw new Error(`main.wasm: ${res.status}`);
  const counted = new Response(res.body.pipeThrough(counter()), {
    headers: { "Content-Type": "application/wasm" },
  });
  const { instance } = await WebAssembly.instantiateStreaming(counted, go.importObject);
  // Not awaited: go.run resolves only when main returns, and main blocks
  // forever so the exported functions stay callable.
  void go.run(instance);
  await started;
}

/**
 * counter passes bytes through and tells the listeners how far along they
 * are. It counts them unpacked, against the size known since the build: the
 * Content-Length is of the compressed file, and a stream does not show how
 * much of that has come.
 */
function counter(): TransformStream<Uint8Array, Uint8Array> {
  let got = 0;
  return new TransformStream({
    transform(chunk, out) {
      got += chunk.length;
      out.enqueue(chunk);
      if (!size) return;
      share = Math.min(got / size, 1);
      for (const f of listeners) f(share);
    },
  });
}

function loadScript(src: string): Promise<void> {
  return new Promise((resolve, reject) => {
    const s = document.createElement("script");
    s.src = src;
    s.onload = () => resolve();
    s.onerror = () => {
      s.remove();
      reject(new Error(`could not load ${src}`));
    };
    document.head.appendChild(s);
  });
}

/** dial opens the single stream to a sender. */
export async function dial(opts: DialOptions): Promise<Stream> {
  await loadWasm();
  if (!globalThis.catdropDial) throw new Error("The catdrop client failed to start.");
  return globalThis.catdropDial(opts);
}

/** newIdentity mints a fresh persistent client identity. */
export async function newIdentity(): Promise<{ privateKey: string; publicKey: string }> {
  await loadWasm();
  if (!globalThis.catdropNewIdentity) throw new Error("The catdrop client failed to start.");
  return globalThis.catdropNewIdentity();
}
