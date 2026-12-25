import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import {
  FrameReader,
  ProtocolError,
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
  chunkRange,
  encodeGet,
  encodeHello,
  encodePutBegin,
  numChunks,
  parseManifest,
  writeFrame,
  type Stream,
} from "./wire.ts";
import { runsOf } from "./session.ts";

const vectors = JSON.parse(
  readFileSync(`${import.meta.dir}/../../testdata/wire-vectors.json`, { encoding: "utf8" }),
) as {
  frames: { name: string; type: number; payload_hex: string; frame_hex: string }[];
  hello: { name: string; version: number; secret_hex: string; peer_key_hex: string; payload_hex: string }[];
  get: { name: string; file_index: number; offset: number; length: number; payload_hex: string }[];
  put_begin: { name: string; filename: string; size: number; payload_hex: string }[];
};

function fromHex(s: string): Uint8Array {
  const out = new Uint8Array(s.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = parseInt(s.slice(i * 2, i * 2 + 2), 16);
  return out;
}

function toHex(b: Uint8Array): string {
  return [...b].map((x) => x.toString(16).padStart(2, "0")).join("");
}

/** A Stream that collects writes and replays a scripted read sequence. */
function fakeStream(reads: (Uint8Array | null)[] = []): Stream & { written: Uint8Array[] } {
  const written: Uint8Array[] = [];
  let i = 0;
  return {
    written,
    publicKey: "",
    async read() {
      return i < reads.length ? reads[i++] : null;
    },
    async write(b) {
      written.push(b);
    },
    async closeWrite() {},
    async close() {},
  };
}

/**
 * These are the same vectors internal/wire's TestGoldenVectors checks in Go.
 * Both implementations encoding identically is what makes the browser and the
 * CLI able to talk to the same sender.
 */
describe("golden vectors (shared with the Go implementation)", () => {
  test("frame encoding", async () => {
    for (const c of vectors.frames) {
      const s = fakeStream();
      await writeFrame(s, c.type, fromHex(c.payload_hex));
      expect(toHex(s.written[0])).toBe(c.frame_hex);
    }
  });

  test("HELLO encoding", () => {
    for (const c of vectors.hello) {
      const got = encodeHello(c.version, fromHex(c.secret_hex), fromHex(c.peer_key_hex));
      expect(toHex(got)).toBe(c.payload_hex);
    }
  });

  test("GET encoding", () => {
    for (const c of vectors.get) {
      expect(toHex(encodeGet(c.file_index, c.offset, c.length))).toBe(c.payload_hex);
    }
  });

  test("PUT_BEGIN encoding", () => {
    for (const c of vectors.put_begin) {
      expect(toHex(encodePutBegin(c.filename, c.size))).toBe(c.payload_hex);
    }
  });

  test("frame type tags match the wire format", () => {
    expect([T_HELLO, T_MANIFEST, T_GET, T_PUT_BEGIN, T_PUT_DATA, T_PUT_END, T_DONE]).toEqual([
      0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
    ]);
    expect([T_OK, T_ERR, T_MANIFEST_RES, T_DATA, T_END]).toEqual([0x81, 0x82, 0x83, 0x84, 0x85]);
  });
});

describe("FrameReader", () => {
  test("reassembles frames split across reads", async () => {
    // The stream hands back arbitrary sized reads, so a frame arriving in
    // pieces -- the common case for a 1 MiB chunk -- must still parse.
    const whole = fromHex("8400000004deadbeef");
    const s = fakeStream([whole.slice(0, 2), whole.slice(2, 6), whole.slice(6)]);
    const r = new FrameReader(s);

    const f = await r.next();
    expect(f?.type).toBe(T_DATA);
    expect(toHex(f!.payload)).toBe("deadbeef");
    expect(await r.next()).toBeNull();
  });

  test("reads several frames from one read", async () => {
    const s = fakeStream([fromHex("8100000000" + "8500000000")]);
    const r = new FrameReader(s);
    expect((await r.next())?.type).toBe(T_OK);
    expect((await r.next())?.type).toBe(T_END);
    expect(await r.next()).toBeNull();
  });

  test("refuses an oversized declared length from the header alone", async () => {
    // No body follows: if this allocated first, it would try to reserve 4 GiB.
    const s = fakeStream([fromHex("84ffffffff")]);
    await expect(new FrameReader(s).next()).rejects.toThrow(ProtocolError);
  });

  test("a truncated frame is an error, not a clean end", async () => {
    const s = fakeStream([fromHex("8400000004dead")]);
    await expect(new FrameReader(s).next()).rejects.toThrow(/ended inside a frame/);
  });

  test("a clean end on a frame boundary returns null", async () => {
    expect(await new FrameReader(fakeStream([])).next()).toBeNull();
  });
});

describe("manifest", () => {
  const good = {
    v: 1,
    mode: "send",
    total_size: 3,
    files: [{ name: "a.txt", size: 3, chunk_size: 1 << 20, chunks: ["00".repeat(32)] }],
  };

  function parse(m: unknown) {
    return parseManifest(new TextEncoder().encode(JSON.stringify(m)));
  }

  test("accepts a valid manifest", () => {
    expect(parse(good).files[0].name).toBe("a.txt");
  });

  test("accepts an inbox, which has no files", () => {
    for (const files of [null, []]) {
      expect(parse({ v: 1, mode: "receive", total_size: 0, files }).files).toEqual([]);
    }
    expect(() => parse({ ...good, files: null })).toThrow("no file list");
  });

  test("accepts an empty file, which has no chunks", () => {
    for (const chunks of [null, []]) {
      const files = [...good.files, { name: "empty", size: 0, chunk_size: 1 << 20, chunks }];
      expect(parse({ ...good, files }).files.at(-1)?.chunks).toEqual([]);
    }
    expect(() => parse({ ...good, files: [{ ...good.files[0], chunks: null }] })).toThrow("has 0 chunk hashes");
  });

  test("rejects manifests that do not add up", () => {
    // The manifest is peer-written and decides what the page writes to disk.
    expect(() => parse({ ...good, total_size: 999 })).toThrow();
    expect(() => parse({ ...good, v: 99 })).toThrow();
    expect(() => parse({ ...good, mode: "sideways" })).toThrow();
    expect(() => parse({ ...good, files: [{ ...good.files[0], chunks: [] }] })).toThrow();
    expect(() => parse({ ...good, files: [{ ...good.files[0], name: "" }] })).toThrow();
    expect(() => parse({ ...good, files: [{ ...good.files[0], chunk_size: 0 }] })).toThrow();
    expect(() =>
      parse({ ...good, files: [{ ...good.files[0], chunk_size: (1 << 20) + 1 }] }),
    ).toThrow();
  });

  test("chunk geometry matches the Go implementation", () => {
    const f = { name: "x", size: (1 << 20) * 2 + 100, chunk_size: 1 << 20, chunks: [] };
    expect(numChunks(f)).toBe(3);
    expect(chunkRange(f, 2)).toEqual({ offset: (1 << 20) * 2, length: 100 });
    expect(chunkRange(f, 99).length).toBe(0);
    expect(numChunks({ name: "e", size: 0, chunk_size: 1 << 20, chunks: [] })).toBe(0);
  });
});

describe("runsOf", () => {
  test("collapses missing chunks into contiguous runs", () => {
    // One request per run rather than per chunk is what keeps throughput off
    // the round-trip floor.
    expect(runsOf([false, false, true, false, true])).toEqual([
      { first: 0, last: 1 },
      { first: 3, last: 3 },
    ]);
    expect(runsOf([true, true])).toEqual([]);
    expect(runsOf([false, false, false])).toEqual([{ first: 0, last: 2 }]);
    expect(runsOf([])).toEqual([]);
  });
});
