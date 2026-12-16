/**
 * The client half of catdrop's session protocol, in the browser.
 *
 * This mirrors internal/session's client: HELLO, then a sequential
 * request/response conversation over one stream.
 */
import { blake3 } from "@noble/hashes/blake3";
import {
  CHUNK_SIZE,
  FrameReader,
  T_DATA,
  T_DONE,
  T_END,
  T_ERR,
  T_GET,
  T_HELLO,
  T_MANIFEST,
  T_MANIFEST_RES,
  T_OK,
  T_PUT_BEGIN,
  T_PUT_DATA,
  T_PUT_END,
  VERSION,
  chunkRange,
  decodeErr,
  encodeGet,
  encodeHello,
  encodePutBegin,
  frameName,
  numChunks,
  parseManifest,
  writeFrame,
  type Manifest,
  type ManifestFile,
  type Stream,
} from "./wire.ts";
import type { ChunkSink } from "./storage.ts";

function hex(b: Uint8Array): string {
  return [...b].map((x) => x.toString(16).padStart(2, "0")).join("");
}

/** hashChunk returns the hex BLAKE3 hash of a chunk, as the manifest carries it. */
export function hashChunk(b: Uint8Array): string {
  return hex(blake3(b));
}

export interface Progress {
  (file: string, done: number, total: number): void;
}

/**
 * closeLinger bounds how long close waits for the sender to close its side
 * after we half-close ours. Mirrors internal/session's closeLinger.
 */
const CLOSE_LINGER_MS = 5000;

/** Session drives one connection to a sender. */
export class Session {
  private reader: FrameReader;
  private closed = false;

  private constructor(
    private stream: Stream,
    reader: FrameReader,
  ) {
    this.reader = reader;
  }

  /**
   * open performs the HELLO exchange.
   *
   * peerKey is this client's own identity. Sending it lets the sender lock
   * its allowlist at the transport level, which is what stops anyone else
   * holding the token from even completing a handshake. Omitting it still
   * works, but drops to a weaker application-level binding.
   */
  static async open(stream: Stream, secret: Uint8Array, peerKey: Uint8Array): Promise<Session> {
    const s = new Session(stream, new FrameReader(stream));
    await writeFrame(stream, T_HELLO, encodeHello(VERSION, secret, peerKey));

    const f = await s.expect();
    if (f.type === T_ERR) {
      throw new Error(`The sender rejected this invitation: ${decodeErr(f.payload)}`);
    }
    if (f.type !== T_OK) {
      throw new Error(`Unexpected reply to HELLO: ${frameName(f.type)}`);
    }
    return s;
  }

  private async expect() {
    const f = await this.reader.next();
    if (f === null) {
      throw new Error("The sender closed the connection. It may have exited or expired.");
    }
    return f;
  }

  /** manifest fetches what the session is offering or accepting. */
  async manifest(): Promise<Manifest> {
    await writeFrame(this.stream, T_MANIFEST);
    const f = await this.expect();
    if (f.type === T_ERR) throw new Error(decodeErr(f.payload));
    if (f.type !== T_MANIFEST_RES) {
      throw new Error(`Unexpected reply to MANIFEST: ${frameName(f.type)}`);
    }
    return parseManifest(f.payload);
  }

  /**
   * download fetches one file, writing chunks to sink as they arrive and
   * verifying each against the manifest before it is written.
   *
   * have lets a resumed transfer skip what is already on disk; it is updated
   * in place as chunks land, so a caller that keeps it across a dropped
   * connection can reconnect and pass it straight back. Contiguous missing
   * chunks are fetched in one request, because a request per chunk would cap
   * throughput at one chunk per round trip, which over a relay is far below
   * the link's capacity.
   */
  async download(
    m: Manifest,
    fileIndex: number,
    sink: ChunkSink,
    onProgress?: Progress,
    have?: boolean[],
  ): Promise<void> {
    const f: ManifestFile = m.files[fileIndex];
    const total = numChunks(f);
    const present = have ?? new Array<boolean>(total).fill(false);

    let done = 0;
    for (let i = 0; i < total; i++) {
      if (present[i]) done += chunkRange(f, i).length;
    }
    onProgress?.(f.name, done, f.size);

    for (const run of runsOf(present)) {
      const start = chunkRange(f, run.first);
      const end = chunkRange(f, run.last);
      const length = end.offset + end.length - start.offset;

      await writeFrame(this.stream, T_GET, encodeGet(fileIndex, start.offset, length));

      let next = run.first;
      for (;;) {
        const fr = await this.expect();
        if (fr.type === T_ERR) {
          throw new Error(`The sender refused the range: ${decodeErr(fr.payload)}`);
        }
        if (fr.type === T_END) {
          if (next !== run.last + 1) {
            throw new Error(
              `The sender ended after ${next - run.first} of ${run.last - run.first + 1} chunks`,
            );
          }
          break;
        }
        if (fr.type !== T_DATA) {
          throw new Error(`Unexpected frame during a transfer: ${frameName(fr.type)}`);
        }
        if (next > run.last) throw new Error("The sender sent more data than was requested");

        const { length: want } = chunkRange(f, next);
        if (fr.payload.length !== want) {
          throw new Error(`Chunk ${next} is ${fr.payload.length} bytes, expected ${want}`);
        }
        if (hashChunk(fr.payload) !== f.chunks[next]) {
          // Not a tampering check -- the tunnel already guarantees integrity.
          // This catches a file that changed under the sender mid-transfer.
          throw new Error(`Chunk ${next} failed its integrity check`);
        }

        await sink.writeChunk(next, fr.payload);
        present[next] = true;
        done += fr.payload.length;
        onProgress?.(f.name, done, f.size);
        next++;
      }
    }
  }

  /** upload sends a file to a sender running in receive mode. */
  async upload(file: File, onProgress?: Progress): Promise<void> {
    await writeFrame(this.stream, T_PUT_BEGIN, encodePutBegin(file.name, file.size));

    const reader = file.stream().getReader();
    let sent = 0;
    let pending = new Uint8Array(0);

    const flush = async (upTo: number) => {
      while (pending.length >= upTo && pending.length > 0) {
        const n = Math.min(pending.length, CHUNK_SIZE);
        await writeFrame(this.stream, T_PUT_DATA, pending.slice(0, n));
        pending = pending.slice(n);
        sent += n;
        onProgress?.(file.name, sent, file.size);
      }
    };

    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      const merged = new Uint8Array(pending.length + value.length);
      merged.set(pending, 0);
      merged.set(value, pending.length);
      pending = merged;
      await flush(CHUNK_SIZE);
    }
    await flush(1);

    if (sent !== file.size) {
      // The file changed size while being read. The sender would reject the
      // PUT_END as short or long; say what happened instead.
      throw new Error(`${file.name} changed size while being sent (${sent} of ${file.size} bytes)`);
    }

    await writeFrame(this.stream, T_PUT_END);
    const f = await this.expect();
    if (f.type === T_ERR) throw new Error(`The sender rejected the upload: ${decodeErr(f.payload)}`);
    if (f.type !== T_OK) throw new Error(`Unexpected reply to PUT_END: ${frameName(f.type)}`);
  }

  /**
   * done tells the sender this side is finished: it has every file, checked,
   * or has uploaded all it meant to. A sender waiting for its recipients
   * waits for this, and has no other way to know. Mirrors internal/session's
   * Client.Done. The sender does not answer, and a failure here costs it
   * only some waiting, so errors are swallowed.
   */
  async done(): Promise<void> {
    if (this.closed) return;
    try {
      await writeFrame(this.stream, T_DONE);
    } catch {
      /* the stream is gone; there is nobody left to tell */
    }
  }

  /**
   * close ends the session cleanly: half-close, wait (bounded) for the
   * sender's own close, then tear the client down.
   *
   * The wait mirrors internal/session's client. Closing outright would make
   * this side the active closer without ever acknowledging the sender's FIN,
   * and the sender's drain-on-exit would then sit out its full timeout on
   * every browser transfer. Reading to EOF first is the acknowledgement it
   * is waiting for.
   */
  async close(): Promise<void> {
    if (this.closed) return;
    this.closed = true;
    try {
      await this.stream.closeWrite();
      await Promise.race([
        (async () => {
          while ((await this.stream.read()) !== null) {
            /* discard until the sender closes */
          }
        })(),
        new Promise<void>((resolve) => setTimeout(resolve, CLOSE_LINGER_MS)),
      ]);
    } catch {
      // The stream may already be gone; the close below is what matters.
    }
    try {
      await this.stream.close();
    } catch {
      /* already closed */
    }
  }
}

interface Run {
  first: number;
  last: number;
}

/** runsOf collapses the missing entries of present into contiguous runs. */
export function runsOf(present: boolean[]): Run[] {
  const out: Run[] = [];
  let i = 0;
  while (i < present.length) {
    if (present[i]) {
      i++;
      continue;
    }
    const first = i;
    while (i + 1 < present.length && !present[i + 1]) i++;
    out.push({ first, last: i });
    i++;
  }
  return out;
}
