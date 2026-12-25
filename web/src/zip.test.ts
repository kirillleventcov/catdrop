import { describe, expect, test } from "bun:test";
import { unzip } from "./unzip.testing.ts";
import { crc32, zip } from "./zip.ts";

const te = new TextEncoder();

/** entry is a file as the page hands it to zip. */
function entry(name: string, text: string) {
  const b = te.encode(text);
  return { name, data: new Blob([b]), crc: crc32(0, b) };
}

/** Large is a blob in size only, so that ZIP64 needs no 4 GB to be tested. */
function large(size: number): Blob {
  const b = new Blob([]);
  Object.defineProperty(b, "size", { value: size });
  return b;
}

describe("crc32", () => {
  test("gives the check value of the standard", () => {
    expect(crc32(0, te.encode("123456789"))).toBe(0xcbf43926);
    expect(crc32(0, new Uint8Array(0))).toBe(0);
  });

  test("comes out the same however the bytes are cut up", () => {
    const b = te.encode("the quick brown fox jumps over the lazy dog");
    for (const cut of [0, 1, 7, b.length]) {
      expect(crc32(crc32(0, b.subarray(0, cut)), b.subarray(cut))).toBe(crc32(0, b));
    }
  });
});

describe("zip", () => {
  test("holds what it was given, in order", async () => {
    const files = [entry("a.txt", "first"), entry("äöü/ネコ.txt", "second"), entry("empty", "")];
    const back = await unzip(zip(files));
    expect(back.map((e) => e.name)).toEqual(["a.txt", "äöü/ネコ.txt", "empty"]);
    expect(back.map((e) => new TextDecoder().decode(e.data))).toEqual(["first", "second", ""]);
    expect(back.map((e) => e.crc)).toEqual(files.map((e) => e.crc));
  });

  test("an archive of nothing is still an archive", async () => {
    expect(await unzip(zip([]))).toEqual([]);
  });

  test("a date before ZIP's first is its first", async () => {
    const b = new Uint8Array(await zip([entry("a", "a")], new Date(1970, 0, 1)).arrayBuffer());
    // 1980, January, the first.
    expect(new DataView(b.buffer).getUint16(12, true)).toBe((1 << 5) | 1);
  });

  test("over 4 GB, sizes and places go where 32 bits do not bind them", async () => {
    const size = 5_000_000_000;
    // The large one is empty, so what comes out is the headers alone.
    const out = zip([{ name: "big", data: large(size), crc: 1 }, entry("after", "x")]);
    const all = new Uint8Array(await out.arrayBuffer());
    const v = new DataView(all.buffer);
    const find = (sig: number, from = 0) => {
      for (let i = from; i + 4 <= all.length; i++) if (v.getUint32(i, true) === sig) return i;
      throw new Error(`no ${sig.toString(16)}`);
    };
    // The large file's own header says "see the extra field", which has both.
    expect(v.getUint32(18, true)).toBe(0xffffffff);
    expect(v.getBigUint64(30 + 3 + 4, true)).toBe(BigInt(size));
    // The second starts past 4 GB, which only the directory's extra can say.
    const second = 30 + 3 + 20 + size;
    const dir1 = find(0x02014b50);
    const dir2 = find(0x02014b50, dir1 + 4);
    expect(v.getUint32(dir2 + 42, true)).toBe(0xffffffff);
    expect(v.getBigUint64(dir2 + 46 + 5 + 4, true)).toBe(BigInt(second));
    // And the end points to a ZIP64 end, which points to the directory.
    const end64 = find(0x06064b50);
    expect(v.getBigUint64(end64 + 48, true)).toBe(BigInt(second + 30 + 5 + 1));
  });
});
