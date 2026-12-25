import { afterEach, beforeEach, describe, expect, mock, test } from "bun:test";
import { blake3 } from "@noble/hashes/blake3";
import type { Client as ClientType, View } from "./client.ts";
import type { Payload } from "./invite.ts";
import {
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
  type Stream,
  writeFrame,
} from "./wire.ts";

/**
 * These run a whole Client against a sender that speaks the real protocol
 * over a stream made here. Only the WebAssembly, and with it the network, is
 * left out.
 */

/** What answers the next dials, in order; the last one goes on answering. */
let dials: (() => Promise<Stream>)[] = [];
let dialled = 0;

mock.module("./wasm.ts", () => ({
  loadWasm: async () => {},
  newIdentity: async () => ({ privateKey: "k", publicKey: btoa("\x01".repeat(32)) }),
  dial: () => dials[Math.min(dialled++, dials.length - 1)](),
}));
const { Client } = await import("./client.ts");
const { encodeDirect } = await import("./invite.ts");

/** pipe is a stream, and the other end of it. */
function pipe() {
  const lane = () => {
    const queue: (Uint8Array | null)[] = [];
    let wake: (() => void) | undefined;
    let broken: Error | undefined;
    return {
      push(b: Uint8Array | null) {
        queue.push(b);
        wake?.();
      },
      cut(e: Error) {
        broken = e;
        wake?.();
      },
      async read(): Promise<Uint8Array | null> {
        for (;;) {
          if (queue.length) {
            const b = queue[0];
            if (b !== null) queue.shift();
            return b;
          }
          if (broken) throw broken;
          await new Promise<void>((r) => (wake = r));
        }
      },
    };
  };
  const down = lane();
  const up = lane();
  let gone = false;
  const end = (read: typeof down, write: typeof up): Stream => ({
    publicKey: "",
    read: () => read.read(),
    async write(b) {
      if (gone) throw new Error("endpoint is closed for send");
      write.push(b.slice());
      await Promise.resolve();
    },
    async closeWrite() {
      write.push(null);
    },
    async close() {
      gone = true;
      write.push(null);
      read.cut(new Error("endpoint is closed for receive"));
    },
  });
  return { client: end(down, up), sender: end(up, down) };
}

const CHUNK = 4;
const te = new TextEncoder();
const hash = (b: Uint8Array) => Buffer.from(blake3(b)).toString("hex");

type Offer = Record<string, string>;

/**
 * FakeSender offers files, or takes them. It does what a test asks at the
 * point it asks for: `after` data frames of the whole session it calls `then`.
 */
class FakeSender {
  uploads: Offer = {};
  /** The offsets of the ranges asked for, over all connections. */
  asked: number[] = [];
  done = false;
  after = Number.POSITIVE_INFINITY;
  then: (end: Stream) => Promise<void> | void = () => {};
  refuse: string | undefined;

  constructor(private offer: Offer | null) {}

  dial = async (): Promise<Stream> => {
    const { client, sender } = pipe();
    void this.serve(sender).catch(() => {});
    return client;
  };

  private manifest() {
    if (!this.offer) return { v: 1, mode: "receive", total_size: 0, files: null };
    const files = Object.entries(this.offer).map(([name, text]) => {
      const b = te.encode(text);
      const chunks = [];
      for (let at = 0; at < b.length; at += CHUNK) chunks.push(hash(b.slice(at, at + CHUNK)));
      return { name, size: b.length, chunk_size: CHUNK, chunks };
    });
    return { v: 1, mode: "send", total_size: files.reduce((n, f) => n + f.size, 0), files };
  }

  private async serve(end: Stream): Promise<void> {
    const r = new FrameReader(end);
    let put = { name: "", text: "" };
    for (;;) {
      const f = await r.next();
      if (!f) return end.close();
      const v = new DataView(f.payload.buffer, f.payload.byteOffset, f.payload.byteLength);
      switch (f.type) {
        case T_HELLO:
          await writeFrame(end, T_OK);
          break;
        case T_MANIFEST:
          await writeFrame(end, T_MANIFEST_RES, te.encode(JSON.stringify(this.manifest())));
          break;
        case T_GET: {
          const all = te.encode(Object.values(this.offer ?? {})[v.getUint32(0)]);
          let at = Number(v.getBigUint64(4));
          const until = at + Number(v.getBigUint64(12));
          this.asked.push(at);
          for (; at < until; at += CHUNK) {
            if (this.after-- === 0) return this.then(end);
            await writeFrame(end, T_DATA, all.slice(at, Math.min(at + CHUNK, until)));
          }
          await writeFrame(end, T_END);
          break;
        }
        case T_PUT_BEGIN:
          put = { name: new TextDecoder().decode(f.payload.subarray(0, -8)), text: "" };
          if (this.refuse) {
            await writeFrame(end, T_ERR, te.encode(this.refuse));
            return end.close();
          }
          break;
        case T_PUT_DATA:
          if (this.after-- === 0) return this.then(end);
          put.text += new TextDecoder().decode(f.payload);
          break;
        case T_PUT_END:
          this.uploads[put.name] = put.text;
          await writeFrame(end, T_OK);
          break;
        case T_DONE:
          this.done = true;
      }
    }
  }
}

/** Where downloads land: a folder that keeps what is written to it. */
let disk: Record<string, string> = {};

function folder(prefix = ""): object {
  return {
    name: "Downloads",
    getDirectoryHandle: async (n: string) => folder(`${prefix}${n}/`),
    getFileHandle: async (n: string, o?: { create?: boolean }) => {
      if (!o?.create) throw new DOMException("", "NotFoundError");
      const bytes: number[] = [];
      return {
        createWritable: async () => ({
          write: async (w: { position: number; data: Uint8Array }) => {
            for (const [i, b] of w.data.entries()) bytes[w.position + i] = b;
          },
          close: async () => {
            disk[prefix + n] = new TextDecoder().decode(new Uint8Array(bytes));
          },
        }),
      };
    },
  };
}

const g = globalThis as Record<string, unknown>;
const invitation: Payload = { v: 1, token: "t", port: 1, session_secret: btoa("\x02".repeat(32)), hint: "hi" };

beforeEach(() => {
  disk = {};
  dialled = 0;
  g.showDirectoryPicker = async () => folder();
  g.showSaveFilePicker = async () => {
    throw new DOMException("closed", "AbortError");
  };
});
afterEach(() => {
  delete g.showDirectoryPicker;
  delete g.showSaveFilePicker;
});

async function connected(...senders: FakeSender[]): Promise<ClientType> {
  dials = senders.map((s) => s.dial);
  const c = new Client("https://node.example");
  await c.open("/", `#${encodeDirect(invitation)}`);
  expect(c.current()).toMatchObject({ step: "ready", hint: "hi" });
  await c.connect();
  return c;
}

/** until waits for the page to say something. */
function until(c: ClientType, what: (v: View) => boolean): Promise<View> {
  return new Promise((ok) => {
    const look = () => {
      if (!what(c.current())) return;
      stop();
      ok(c.current());
    };
    const stop = c.subscribe(look);
    look();
  });
}

const files = { "trip/a.txt": "0123456789abcdef", "trip/b.txt": "", "c.txt": "hello" };
const pick = (path: string, text: string) => ({ path, file: new File([text], path) });

describe("Client", () => {
  test("downloads everything, and tells the sender so", async () => {
    const s = new FakeSender(files);
    const c = await connected(s);
    expect(c.current()).toMatchObject({ step: "offered", mode: "send", total: 21 });
    // From here on the invitation is this browser's.
    expect(c.current().command).toBeUndefined();
    await c.download();
    expect(c.current()).toMatchObject({ step: "done", done: 21, finished: 3, saved: { where: "Downloads" } });
    expect(disk).toEqual(files);
    await Bun.sleep(1);
    expect(s.done).toBe(true);
  });

  test("closing the folder dialog leaves the offer standing", async () => {
    const c = await connected(new FakeSender({ "one.txt": "1" }));
    await c.download();
    expect(c.current().step).toBe("offered");
  });

  test("a connection that breaks is made again, and only the rest fetched", async () => {
    const s = new FakeSender(files);
    s.after = 2;
    s.then = (end) => {
      s.after = Number.POSITIVE_INFINITY;
      return end.close();
    };
    const c = await connected(s);
    const steps: string[] = [];
    c.subscribe(() => steps.at(-1) !== c.current().step && steps.push(c.current().step));
    await c.download();
    expect(steps).toEqual(["moving", "reconnecting", "moving", "done"]);
    expect(s.asked).toEqual([0, 2 * CHUNK, 0]); // the second is the rest of the first file
    expect(disk).toEqual(files);
  });

  test("stopping keeps what is there, and continuing goes on from it", async () => {
    const s = new FakeSender(files);
    s.after = 3;
    s.then = () => new Promise(() => {}); // says nothing more
    const c = await connected(s);
    const over = c.download();
    await until(c, (v) => v.done === 3 * CHUNK);
    c.stop();
    await over;
    expect(c.current()).toMatchObject({ step: "stopped", done: 12, finished: 0 });
    expect(disk).toEqual({});
    s.after = Number.POSITIVE_INFINITY;
    await c.resume();
    expect(c.current()).toMatchObject({ step: "done", took: undefined });
    expect(s.asked.slice(0, 2)).toEqual([0, 12]);
    expect(disk).toEqual(files);
  });

  test("a sender who stops is given one more try, and then said to have stopped", async () => {
    const s = new FakeSender(files);
    s.after = 1;
    s.then = (end) => end.close();
    const c = await connected(s);
    dials.push(async () => {
      throw Object.assign(new Error("no answer"), { code: "unreachable" });
    });
    await c.download();
    expect(dialled).toBe(2);
    expect(c.current()).toMatchObject({ step: "failed", done: CHUNK, problem: { title: "The sender has stopped", retry: true } });
  });

  test("a different offer behind the same invitation ends the transfer", async () => {
    const s = new FakeSender(files);
    s.after = 1;
    s.then = (end) => end.close();
    const c = await connected(s, new FakeSender({ "other.txt": "x" }));
    await c.download();
    expect(c.current()).toMatchObject({ step: "failed", problem: { title: "The sender changed the offer", retry: false } });
  });

  test("uploads to an inbox, under the paths things were picked by", async () => {
    const s = new FakeSender(null);
    const c = await connected(s);
    expect(c.current()).toMatchObject({ step: "offered", mode: "receive", files: [] });
    await c.upload([pick("trip/a.txt", "aaa"), pick("empty", "")]);
    expect(c.current()).toMatchObject({ step: "done", done: 3, finished: 2 });
    expect(s.uploads).toEqual({ "trip/a.txt": "aaa", empty: "" });
  });

  test("an upload that is cut off sends that file again, whole", async () => {
    const s = new FakeSender(null);
    s.after = 1;
    s.then = (end) => {
      s.after = Number.POSITIVE_INFINITY;
      return end.close();
    };
    const c = await connected(s);
    await c.upload([pick("a", "first"), pick("b", "second")]);
    expect(c.current().step).toBe("done");
    expect(s.uploads).toEqual({ a: "first", b: "second" });
  });

  test("an inbox that cannot save says why, and is not taken for a lost connection", async () => {
    const s = new FakeSender(null);
    s.refuse = "write failed";
    const c = await connected(s);
    // Big enough that the refusal comes while it is still being sent.
    await c.upload([pick("big", "x".repeat(3 << 20))]);
    expect(dialled).toBe(1);
    expect(c.current()).toMatchObject({ step: "failed", problem: { title: "They could not save it", retry: true } });
  });

  test("an address with no invitation in it is the front page", async () => {
    const c = new Client("https://node.example");
    await c.open("/", "");
    expect(c.current().step).toBe("none");
  });
});
