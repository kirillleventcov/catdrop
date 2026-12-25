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
  Truncated,
  VERSION,
  chunkRange,
  decodeErr,
  encodeGet,
  encodeHello,
  encodePutBegin,
  frameName,
  numChunks,
  parseManifest,
  ProtocolError,
  writeFrame,
  type Frame,
  type Manifest,
  type ManifestFile,
  type Stream,
} from "./wire.ts";
import { ConnectionLost, Problem, Refused } from "./problem.ts";
import type { ChunkSink } from "./storage.ts";

function hex(b: Uint8Array): string {
  return [...b].map((x) => x.toString(16).padStart(2, "0")).join("");
}

/** hashChunk returns the hex BLAKE3 hash of a chunk, as the manifest carries it. */
export function hashChunk(b: Uint8Array): string {
  return hex(blake3(b));
}

/** Progress is told how much of a file has crossed, as it does. */
export type Progress = (done: number) => void;

/**
 * QUIET_MS is how long nothing at all may cross while something is owed. A
 * computer that has gone to sleep closes no connection, so silence is the
 * only sign of it there is. It is silence that counts and not how long a
 * chunk takes, which over a poor line can be longer than this.
 */
const QUIET_MS = 45_000;

/**
 * STORE_MS is that for an uploaded file's receipt. Up to several megabytes of
 * the file are still on their way when the last of it has been written, and
 * then it waits for a disk.
 */
const STORE_MS = 300_000;

/** PIECE is how much is written at a time, so that a slow line shows. */
const PIECE = 64 << 10;

/**
 * closeLinger bounds how long close waits for the sender to close its side
 * after we half-close ours. Mirrors internal/session's closeLinger.
 */
const CLOSE_LINGER_MS = 5000;

/** within settles as p does, or fails with a ConnectionLost after ms. */
async function within<T>(p: Promise<T>, ms: number): Promise<T> {
  if (!Number.isFinite(ms)) return p;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new ConnectionLost("the sender went quiet")), ms);
  });
  try {
    return await Promise.race([p, late]);
  } finally {
    clearTimeout(timer);
  }
}

/** Session drives one connection to a sender. */
export class Session {
  private reader: FrameReader;
  private closed = false;
  /** How long a read may take. */
  private patience = QUIET_MS;
  /** Hears how much of the frame being read has arrived. */
  private arriving: ((held: number) => void) | undefined;

  private constructor(private stream: Stream) {
    this.reader = new FrameReader(
      { read: () => within(stream.read(), this.patience) },
      (held) => this.arriving?.(held),
    );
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
    const s = new Session(stream);
    await s.write(T_HELLO, encodeHello(VERSION, secret, peerKey));
    s.want(await s.reply(), T_OK);
    return s;
  }

  /** write sends one frame, telling onSent how much of it has gone. */
  private async write(type: number, payload?: Uint8Array, onSent?: Progress): Promise<void> {
    const write = async (b: Uint8Array) => {
      for (let at = 0; at < b.length; at += PIECE) {
        await within(this.stream.write(b.subarray(at, at + PIECE)), QUIET_MS);
        onSent?.(Math.min(at + PIECE, b.length));
      }
    };
    try {
      await writeFrame({ write }, type, payload);
    } catch (e) {
      throw e instanceof ConnectionLost ? e : new ConnectionLost();
    }
  }

  /** reply waits for the next frame. */
  private async reply(): Promise<Frame> {
    let f: Frame | null;
    try {
      f = await this.reader.next();
    } catch (e) {
      // What a stream breaks with is the transport's business. A frame that
      // breaks the protocol is not a connection to try again.
      if (e instanceof ProtocolError && !(e instanceof Truncated)) throw e;
      if (e instanceof ConnectionLost) throw e;
      const closed = e instanceof Truncated || /reset by peer/.test(String(e));
      throw new ConnectionLost(undefined, closed);
    }
    if (f === null) throw new ConnectionLost("the sender closed the connection", true);
    return f;
  }

  /** want checks that a reply is of the type the request calls for. */
  private want(f: Frame, type: number): Frame {
    if (f.type === T_ERR) throw new Refused(decodeErr(f.payload));
    if (f.type !== type) {
      throw new ProtocolError(`the sender answered with ${frameName(f.type)}, not ${frameName(type)}`);
    }
    return f;
  }

  /** manifest fetches what the session is offering or accepting. */
  async manifest(): Promise<Manifest> {
    await this.write(T_MANIFEST);
    return parseManifest(this.want(await this.reply(), T_MANIFEST_RES).payload);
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
   *
   * onProgress counts a chunk as it arrives, before it has been checked, and
   * present only once it is safe.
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
    onProgress?.(done);

    for (const run of runsOf(present)) {
      const start = chunkRange(f, run.first);
      const end = chunkRange(f, run.last);
      const length = end.offset + end.length - start.offset;

      await this.write(T_GET, encodeGet(fileIndex, start.offset, length));

      let next = run.first;
      for (;;) {
        const want = next <= run.last ? chunkRange(f, next).length : 0;
        this.arriving = (held) => onProgress?.(done + Math.min(held, want));
        const fr = await this.reply().finally(() => (this.arriving = undefined));
        if (fr.type === T_END && next === run.last + 1) break;
        this.want(fr, T_DATA);
        if (next > run.last) throw new ProtocolError("the sender sent more data than was requested");

        if (fr.payload.length !== want) {
          throw new ProtocolError(`chunk ${next} is ${fr.payload.length} bytes, want ${want}`);
        }
        if (hashChunk(fr.payload) !== f.chunks[next]) {
          // Not a tampering check -- the tunnel already guarantees integrity.
          // This catches a file that changed under the sender mid-transfer.
          throw new Refused("file changed while being sent");
        }

        await sink.writeChunk(next, fr.payload);
        present[next] = true;
        done += fr.payload.length;
        onProgress?.(done);
        next++;
      }
    }
  }

  /** upload sends a file, under name, to a sender running in receive mode. */
  async upload(name: string, file: Blob, onProgress?: Progress): Promise<void> {
    onProgress?.(0);
    await this.write(T_PUT_BEGIN, encodePutBegin(name, file.size));

    // The sender answers once, when the file is in place, or as soon as it
    // will not take it. Listening from the start is what lets a full disk at
    // the other end be reported as one, and not as a dropped connection.
    let early: Frame | undefined;
    this.patience = Number.POSITIVE_INFINITY;
    const answer = this.reply();
    answer.then((f) => (early = f), () => {});

    try {
      for (let at = 0; at < file.size && !early; at += CHUNK_SIZE) {
        const chunk = await readSlice(name, file, at);
        await this.write(T_PUT_DATA, chunk, (n) => onProgress?.(at + Math.min(n, chunk.length)));
      }
      if (!early) await this.write(T_PUT_END);
    } catch (e) {
      // A refusal may still be on its way in after the writes have failed.
      if (e instanceof ConnectionLost) this.want(await within(answer, 500).catch(() => { throw e; }), T_OK);
      throw e;
    }
    this.want(await within(answer, STORE_MS), T_OK);
    this.patience = QUIET_MS;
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
      await this.write(T_DONE);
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
    await this.abandon();
  }

  /** abandon drops the connection at once, saying nothing. */
  async abandon(): Promise<void> {
    this.closed = true;
    try {
      await this.stream.close();
    } catch {
      /* already closed */
    }
  }
}

/**
 * readSlice reads one chunk of a chosen file. The browser refuses once the
 * file has changed since it was chosen, which is not the network's doing.
 */
async function readSlice(name: string, file: Blob, at: number): Promise<Uint8Array> {
  const end = Math.min(at + CHUNK_SIZE, file.size);
  try {
    const b = new Uint8Array(await file.slice(at, end).arrayBuffer());
    if (b.length === end - at) return b;
  } catch {
    /* said below */
  }
  throw new Problem(
    "A file cannot be read any more",
    `“${name}” was changed, moved or deleted after you chose it. Open the invitation again and choose it anew.`,
    false,
  );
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
