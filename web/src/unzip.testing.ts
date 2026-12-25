/** A reader for archives, to test the writer with. It believes nothing. */
export async function unzip(blob: Blob): Promise<{ name: string; crc: number; data: Uint8Array }[]> {
  const b = new Uint8Array(await blob.arrayBuffer());
  const v = new DataView(b.buffer);
  const end = b.length - 22;
  if (v.getUint32(end, true) !== 0x06054b50) throw new Error("no end of central directory");
  const n = v.getUint16(end + 10, true);
  const size = v.getUint32(end + 12, true);
  let at = v.getUint32(end + 16, true);
  if (at + size !== end) throw new Error(`the directory ends at ${at + size}, not at ${end}`);

  const out = [];
  let expected = 0; // where the next file's own header has to be
  for (let i = 0; i < n; i++) {
    if (v.getUint32(at, true) !== 0x02014b50) throw new Error(`entry ${i} has no header`);
    const crc = v.getUint32(at + 16, true);
    const packed = v.getUint32(at + 20, true);
    const length = v.getUint32(at + 24, true);
    const nameLength = v.getUint16(at + 28, true);
    const extra = v.getUint16(at + 30, true);
    const local = v.getUint32(at + 42, true);
    const name = new TextDecoder("utf-8", { fatal: true }).decode(b.subarray(at + 46, at + 46 + nameLength));

    if (local !== expected) throw new Error(`${name} is said to be at ${local}, not ${expected}`);
    if (packed !== length) throw new Error(`${name} is stored, but its two sizes differ`);
    if (v.getUint32(local, true) !== 0x04034b50) throw new Error(`${name} has no local header`);
    if (v.getUint32(local + 14, true) !== crc || v.getUint32(local + 22, true) !== length) {
      throw new Error(`${name}'s two headers disagree`);
    }
    const start = local + 30 + v.getUint16(local + 26, true) + v.getUint16(local + 28, true);
    out.push({ name, crc, data: b.slice(start, start + length) });
    expected = start + length;
    at += 46 + nameLength + extra;
  }
  return out;
}
