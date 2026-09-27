/**
 * Loading catdrop's WebAssembly client.
 *
 * The binary is tens of megabytes uncompressed, so it must be served with
 * Content-Encoding negotiation; the browser then decompresses it as it
 * streams. See web/README.md for why that rules out some hosting options.
 */
import type { Stream } from "./wire.ts";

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
  var catdropDial:
    | ((opts: {
        token: string;
        port: number;
        privateKey?: string;
        verbose?: boolean;
      }) => Promise<Stream>)
    | undefined;
}

let ready: Promise<void> | undefined;

/** loadWasm starts the client, at most once per page. */
export function loadWasm(wasmURL = "/main.wasm", execURL = "/wasm_exec.js"): Promise<void> {
  if (ready) return ready;

  ready = (async () => {
    await loadScript(execURL);
    const go = new globalThis.Go();

    const started = new Promise<void>((resolve) => {
      globalThis.onCatdropReady = () => resolve();
    });

    const result = await WebAssembly.instantiateStreaming(fetch(wasmURL), go.importObject);
    // Not awaited: go.run resolves only when main returns, and main blocks
    // forever so the exported functions stay callable.
    void go.run(result.instance);
    await started;
  })();

  return ready;
}

function loadScript(src: string): Promise<void> {
  return new Promise((resolve, reject) => {
    const s = document.createElement("script");
    s.src = src;
    s.onload = () => resolve();
    s.onerror = () => reject(new Error(`Could not load ${src}`));
    document.head.appendChild(s);
  });
}

/** dial opens the single stream to a sender. */
export async function dial(
  token: string,
  port: number,
  privateKey: string,
  verbose = false,
): Promise<Stream> {
  await loadWasm();
  if (!globalThis.catdropDial) throw new Error("The catdrop client failed to start.");
  return globalThis.catdropDial({ token, port, privateKey, verbose });
}

/** newIdentity mints a fresh persistent client identity. */
export async function newIdentity(): Promise<{ privateKey: string; publicKey: string }> {
  await loadWasm();
  if (!globalThis.catdropNewIdentity) throw new Error("The catdrop client failed to start.");
  return globalThis.catdropNewIdentity();
}
