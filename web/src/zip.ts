/**
 * A ZIP archive with nothing compressed, for browsers that can hand over a
 * download but not write into a folder: several files, or files in folders,
 * arrive as one.
 *
 * Only the headers are built here. The files go in as the Blobs they already
 * are, so an archive takes no more memory than its files did.
 */

const TABLE = (() => {
  const t = new Uint32Array(256);
  for (let i = 0; i < 256; i++) {
    let c = i;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    t[i] = c;
  }
  return t;
})();

/** crc32 continues a CRC-32 over more bytes; start it from 0. */
export function crc32(crc: number, b: Uint8Array): number {
  let c = ~crc;
  for (let i = 0; i < b.length; i++) c = TABLE[(c ^ b[i]) & 0xff] ^ (c >>> 8);
  return ~c >>> 0;
}

export interface ZipEntry {
  /** A slash-separated relative path. */
  name: string;
  data: Blob;
  crc: number;
}

const MAX32 = 0xffffffff;
const MAX16 = 0xffff;

/** zip puts entries into one archive, in order. */
export function zip(entries: ZipEntry[], when = new Date()): Blob {
  const parts: BlobPart[] = [];
  const directory: BlobPart[] = [];
  let at = 0;
  let directorySize = 0;

  const { time, date } = dosTime(when);
  for (const e of entries) {
    const name = new TextEncoder().encode(e.name);
    const size = e.data.size;
    const large = size >= MAX32;

    // Bit 11 of the flags says the name is UTF-8.
    const local = record(30)
      .u32(0x04034b50).u16(large ? 45 : 20).u16(0x0800).u16(0).u16(time).u16(date)
      .u32(e.crc).u32(large ? MAX32 : size).u32(large ? MAX32 : size)
      .u16(name.length).u16(large ? 20 : 0).done();
    const localExtra = large ? record(20).u16(1).u16(16).u64(size).u64(size).done() : EMPTY;
    parts.push(local, name, localExtra, e.data);

    const far = at >= MAX32;
    const wide = (large ? 16 : 0) + (far ? 8 : 0);
    const extra = record(wide ? wide + 4 : 0);
    if (wide) extra.u16(1).u16(wide);
    if (large) extra.u64(size).u64(size);
    if (far) extra.u64(at);
    // Made on Unix (3), so that the mode in the last field but one, a plain
    // file its owner can write, is believed.
    const central = record(46)
      .u32(0x02014b50).u16((3 << 8) | 45).u16(wide ? 45 : 20).u16(0x0800).u16(0).u16(time).u16(date)
      .u32(e.crc).u32(large ? MAX32 : size).u32(large ? MAX32 : size)
      .u16(name.length).u16(wide ? wide + 4 : 0).u16(0).u16(0).u16(0).u32((0o100644 << 16) >>> 0)
      .u32(far ? MAX32 : at).done();
    directory.push(central, name, extra.done());
    directorySize += central.length + name.length + (wide ? wide + 4 : 0);
    at += local.length + name.length + localExtra.length + size;
  }

  const n = entries.length;
  const end: BlobPart[] = [];
  if (n >= MAX16 || at >= MAX32 || directorySize >= MAX32) {
    end.push(
      record(56).u32(0x06064b50).u64(44).u16((3 << 8) | 45).u16(45).u32(0).u32(0)
        .u64(n).u64(n).u64(directorySize).u64(at).done(),
      record(20).u32(0x07064b50).u32(0).u64(at + directorySize).u32(1).done(),
    );
  }
  end.push(
    record(22).u32(0x06054b50).u16(0).u16(0).u16(Math.min(n, MAX16)).u16(Math.min(n, MAX16))
      .u32(Math.min(directorySize, MAX32)).u32(Math.min(at, MAX32)).u16(0).done(),
  );
  return new Blob([...parts, ...directory, ...end], { type: "application/zip" });
}

const EMPTY = new Uint8Array(0);

/** record writes little-endian fields one after another. */
function record(size: number) {
  const b = new Uint8Array(size);
  const v = new DataView(b.buffer);
  let at = 0;
  const r = {
    u16(n: number) {
      v.setUint16(at, n, true);
      at += 2;
      return r;
    },
    u32(n: number) {
      v.setUint32(at, n, true);
      at += 4;
      return r;
    },
    u64(n: number) {
      v.setBigUint64(at, BigInt(n), true);
      at += 8;
      return r;
    },
    done() {
      if (at !== size) throw new Error(`zip: a ${size}-byte record holds ${at}`);
      return b;
    },
  };
  return r;
}

/** dosTime is a local time as ZIP has it: from 1980, to two seconds. */
function dosTime(d: Date): { time: number; date: number } {
  const year = Math.min(Math.max(d.getFullYear(), 1980), 2107);
  return {
    time: (d.getHours() << 11) | (d.getMinutes() << 5) | (d.getSeconds() >> 1),
    date: ((year - 1980) << 9) | ((d.getMonth() + 1) << 5) | d.getDate(),
  };
}
