import { afterEach, beforeEach, describe, expect, jest, test } from "bun:test";
import { ConnectionLost, Refused } from "./problem.ts";
import { Session, hashChunk, runsOf } from "./session.ts";
import type { ChunkSink } from "./storage.ts";
import { T_DATA, T_END, T_ERR, T_GET, T_OK, T_PUT_END, type Manifest, type Stream, writeFrame } from "./wire.ts";

const te = new TextEncoder();
const SECRET = new Uint8Array(32);
const KEY = new Uint8Array(32);

/** Wire is a stream whose other end is the test. */
class Wire implements Stream {
  publicKey = "";
  sent: number[] = []; // the types of the frames that were written
  /** Runs before a write goes through, and may hold it up. */
  gate: (bytes: number) => Promise<void> = async () => {};
  private queue: (Uint8Array | null)[] = [];
  private wake: (() => void) | undefined;

  push(b: Uint8Array | null) {
    this.queue.push(b);
    this.wake?.();
  }
  /** frame delivers one whole frame. */
  frame(type: number, payload?: Uint8Array) {
    void writeFrame({ write: async (b) => this.push(b) }, type, payload);
  }
  async read() {
    while (this.queue.length === 0) await new Promise<void>((r) => (this.wake = r));
    return this.queue.shift() as Uint8Array | null;
  }
  private owed = 0;
  async write(b: Uint8Array) {
    // A frame starts wherever the last one ended: a type and a length.
    if (this.owed === 0) {
      this.sent.push(b[0]);
      this.owed = 5 + new DataView(b.buffer, b.byteOffset).getUint32(1);
    }
    this.owed -= b.length;
    await this.gate(b.length);
  }
  async closeWrite() {}
  async close() {}
}

async function session(): Promise<{ w: Wire; s: Session }> {
  const w = new Wire();
  w.frame(T_OK);
  return { w, s: await Session.open(w, SECRET, KEY) };
}

/** tick lets ms go by, a second at a time, with everything it sets off. */
async function tick(ms: number) {
  for (let t = 0; t < ms; t += 1000) {
    jest.advanceTimersByTime(1000);
    for (let i = 0; i < 5; i++) await new Promise<void>((r) => setImmediate(r)); // which is not faked
  }
}

/** outcome is what p has come to so far. */
function outcome(p: Promise<unknown>): { now: unknown } {
  const o: { now: unknown } = { now: "pending" };
  p.then(
    () => (o.now = "fine"),
    (e) => (o.now = e),
  );
  return o;
}

function offering(...chunks: Uint8Array[]): Manifest {
  const size = chunks.reduce((n, c) => n + c.length, 0);
  const file = { name: "f", size, chunk_size: chunks[0].length, chunks: chunks.map(hashChunk) };
  return { v: 1, mode: "send", total_size: size, files: [file] };
}

class Kept implements ChunkSink {
  chunks: Uint8Array[] = [];
  async writeChunk(i: number, d: Uint8Array) {
    this.chunks[i] = d.slice();
  }
  async finish() {}
  async restart() {}
}

beforeEach(() => void jest.useFakeTimers());
afterEach(() => void jest.useRealTimers());

describe("download", () => {
  const big = new Uint8Array(100_000).fill(1);

  test("a line that crawls is not one that is dead", async () => {
    const { w, s } = await session();
    const seen: number[] = [];
    const to = new Kept();
    const o = outcome(s.download(offering(big), 0, to, (n) => seen.push(n)));
    // One chunk, a thousandth at a time, half a minute between them.
    const whole: Uint8Array[] = [];
    await writeFrame({ write: async (b) => void whole.push(b) }, T_DATA, big);
    const bytes = new Uint8Array(await new Blob(whole as BlobPart[]).arrayBuffer());
    for (let at = 0; at < bytes.length; at += 10_000) {
      await tick(30_000);
      expect(o.now).toBe("pending");
      w.push(bytes.slice(at, at + 10_000));
    }
    w.frame(T_END);
    await tick(1000);
    expect(o.now).toBe("fine");
    expect(to.chunks[0]).toEqual(big);
    // And all along the page could say how far it had come.
    expect(new Set(seen).size).toBeGreaterThan(8);
    expect(seen).toEqual([...seen].sort((a, b) => a - b));
  });

  test("silence is a lost connection, but not one the sender closed", async () => {
    const { s } = await session();
    const o = outcome(s.download(offering(big), 0, new Kept()));
    await tick(44_000);
    expect(o.now).toBe("pending");
    await tick(2000);
    expect(o.now).toBeInstanceOf(ConnectionLost);
    expect((o.now as ConnectionLost).closed).toBe(false);
  });

  test("the end of the stream is the sender closing it", async () => {
    const { w, s } = await session();
    const o = outcome(s.download(offering(big), 0, new Kept()));
    w.push(null);
    await tick(1000);
    expect(o.now).toMatchObject({ name: "ConnectionLost", closed: true });
  });

  test("asks only for the chunks that are missing", async () => {
    const { w, s } = await session();
    const parts = ["aa", "bb", "cc"].map((x) => te.encode(x));
    const have = [false, true, false];
    const to = new Kept();
    const o = outcome(s.download(offering(...parts), 0, to, undefined, have));
    w.frame(T_DATA, parts[0]);
    w.frame(T_END);
    w.frame(T_DATA, parts[2]);
    w.frame(T_END);
    await tick(1000);
    expect(o.now).toBe("fine");
    expect(w.sent.filter((t) => t === T_GET).length).toBe(2);
    expect(have).toEqual([true, true, true]);
    expect(to.chunks[1]).toBeUndefined();
  });

  test("a chunk that is not what was offered is never written", async () => {
    const { w, s } = await session();
    const to = new Kept();
    const o = outcome(s.download(offering(te.encode("aa")), 0, to));
    w.frame(T_DATA, te.encode("ab"));
    await tick(1000);
    expect(o.now).toMatchObject({ name: "Refused", reason: "file changed while being sent" });
    expect(to.chunks).toEqual([]);
  });
});

describe("upload", () => {
  test("a line that crawls is not one that is dead", async () => {
    const { w, s } = await session();
    w.gate = () => new Promise((r) => setTimeout(r, 30_000));
    const o = outcome(s.upload("f", new Blob([new Uint8Array(300_000)])));
    await tick(250_000);
    expect(o.now).toBe("pending");
    expect(w.sent.at(-1)).toBe(T_PUT_END);
    // The disk at the other end may take its time as well.
    await tick(200_000);
    expect(o.now).toBe("pending");
    w.frame(T_OK);
    await tick(1000);
    expect(o.now).toBe("fine");
  });

  test("a write nobody takes is a lost connection", async () => {
    const { w, s } = await session();
    w.gate = () => new Promise(() => {});
    const o = outcome(s.upload("f", new Blob([new Uint8Array(300_000)])));
    await tick(48_000);
    expect(o.now).toBeInstanceOf(ConnectionLost);
  });

  test("a refusal is heard while still sending, and after the line broke", async () => {
    for (const breaks of [false, true]) {
      const { w, s } = await session();
      let writes = 0;
      w.gate = async () => {
        if (++writes !== 3) return;
        w.frame(T_ERR, te.encode("cannot write here"));
        if (breaks) throw new Error("endpoint is closed for send");
      };
      const o = outcome(s.upload("f", new Blob([new Uint8Array(9 << 20)])));
      await tick(3000);
      expect(o.now).toBeInstanceOf(Refused);
      expect((o.now as Refused).reason).toBe("cannot write here");
      expect(w.sent).not.toContain(T_PUT_END);
    }
  });
});

test("runsOf finds what is missing", () => {
  const T = true;
  const F = false;
  expect(runsOf([])).toEqual([]);
  expect(runsOf([T, T])).toEqual([]);
  expect(runsOf([F, F, T, F])).toEqual([
    { first: 0, last: 1 },
    { first: 3, last: 3 },
  ]);
});
