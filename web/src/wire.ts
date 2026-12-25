/**
 * catdrop's framed binary protocol, mirroring internal/wire in Go.
 *
 * Keep the two in sync. The frame layout, the type tags and the caps are the
 * wire format; changing one side alone breaks every transfer.
 *
 * This is framing rather than HTTP because the tunnel gives us a raw byte
 * stream with no HTTP client. The tunnel already provides confidentiality,
 * integrity and peer authentication, so HTTP would contribute nothing here
 * but a parser to write.
 */

/** Client -> server frame types. */
export const T_HELLO = 0x01;
export const T_MANIFEST = 0x02;
export const T_GET = 0x03;
export const T_PUT_BEGIN = 0x04;
export const T_PUT_DATA = 0x05;
export const T_PUT_END = 0x06;
/** Empty: the client has all it came for, or has sent all it had. */
export const T_DONE = 0x07;

/** Server -> client frame types. */
export const T_OK = 0x81;
export const T_ERR = 0x82;
export const T_MANIFEST_RES = 0x83;
export const T_DATA = 0x84;
export const T_END = 0x85;

/** Manifest chunk size, and the payload size of a full DATA frame. */
export const CHUNK_SIZE = 1 << 20;

export const MAX_DATA_FRAME = CHUNK_SIZE;
export const MAX_CONTROL_FRAME = 64 << 10;
export const MAX_MANIFEST_FRAME = 4 << 20;

export const HEADER_SIZE = 5;
export const VERSION = 1;
export const SECRET_SIZE = 32;

export function frameName(t: number): string {
  const names: Record<number, string> = {
    [T_HELLO]: "HELLO",
    [T_MANIFEST]: "MANIFEST",
    [T_GET]: "GET",
    [T_PUT_BEGIN]: "PUT_BEGIN",
    [T_PUT_DATA]: "PUT_DATA",
    [T_PUT_END]: "PUT_END",
    [T_DONE]: "DONE",
    [T_OK]: "OK",
    [T_ERR]: "ERR",
    [T_MANIFEST_RES]: "MANIFEST_RES",
    [T_DATA]: "DATA",
    [T_END]: "END",
  };
  return names[t] ?? `Type(0x${t.toString(16).padStart(2, "0")})`;
}

/** maxPayload returns the payload cap for a frame type. */
export function maxPayload(t: number): number {
  if (t === T_DATA || t === T_PUT_DATA) return MAX_DATA_FRAME;
  if (t === T_MANIFEST_RES) return MAX_MANIFEST_FRAME;
  return MAX_CONTROL_FRAME;
}

export class ProtocolError extends Error {
  constructor(message: string) {
    super(`wire: protocol error: ${message}`);
    this.name = "ProtocolError";
  }
}

/** Truncated is a stream that stopped in the middle of a frame. */
export class Truncated extends ProtocolError {
  constructor(where: string) {
    super(`stream ended inside a frame ${where}`);
    this.name = "Truncated";
  }
}

/** The byte stream the WASM client hands back. */
export interface Stream {
  publicKey: string;
  read(): Promise<Uint8Array | null>;
  write(b: Uint8Array): Promise<void>;
  closeWrite(): Promise<void>;
  /**
   * close tears the client down. It resolves only once the engine is gone,
   * which is deliberately a little after the stream itself closed: the final
   * ACK has to leave this process first, or the sender waits out its drain
   * timeout on every transfer.
   */
  close(): Promise<void>;
}

export interface Frame {
  type: number;
  payload: Uint8Array;
}

/**
 * FrameReader turns the stream's arbitrary-sized reads into whole frames.
 *
 * The stream is pull-based, so this only asks for more bytes when a frame is
 * incomplete. That is what makes a fast sender stall on TCP backpressure
 * rather than filling browser memory.
 */
export class FrameReader {
  /** What has been read and not yet used, in the pieces it came in. */
  private pieces: Uint8Array[] = [];
  private held = 0;
  private eof = false;

  /** onBytes, if given, hears how much of the frame under way is here. */
  constructor(
    private stream: Pick<Stream, "read">,
    private onBytes?: (held: number) => void,
  ) {}

  /** fill reads until at least n bytes are held, or the stream ends. */
  private async fill(n: number): Promise<boolean> {
    while (this.held < n) {
      if (this.eof) return false;
      const chunk = await this.stream.read();
      if (chunk === null) {
        this.eof = true;
        return false;
      }
      this.pieces.push(chunk);
      this.held += chunk.length;
      this.onBytes?.(Math.min(this.held, n));
    }
    return true;
  }

  /** take returns the next n bytes, which fill has made sure are there. */
  private take(n: number): Uint8Array {
    const out = new Uint8Array(n);
    let at = 0;
    let used = 0;
    while (at < n) {
      const p = this.pieces[used];
      const part = p.subarray(0, n - at);
      out.set(part, at);
      at += part.length;
      if (part.length === p.length) used++;
      else this.pieces[used] = p.subarray(part.length);
    }
    this.pieces.splice(0, used);
    this.held -= n;
    return out;
  }

  /**
   * next returns the next frame, or null at a clean end of stream.
   *
   * A stream that ends mid-frame throws instead, so a transfer cut short is
   * never mistaken for a complete one.
   */
  async next(): Promise<Frame | null> {
    if (!(await this.fill(HEADER_SIZE))) {
      if (this.held === 0) return null; // clean EOF on a frame boundary
      throw new Truncated("header");
    }
    const header = this.take(HEADER_SIZE);
    const type = header[0];
    const len = new DataView(header.buffer).getUint32(1, false);

    const cap = maxPayload(type);
    if (len > cap) {
      // Checked from the header alone, before anything is allocated.
      throw new ProtocolError(
        `${frameName(type)} frame declares ${len} bytes, cap is ${cap}`,
      );
    }
    if (!(await this.fill(len))) throw new Truncated("payload");
    return { type, payload: this.take(len) };
  }
}

/** writeFrame emits one frame. */
export async function writeFrame(
  stream: Pick<Stream, "write">,
  type: number,
  payload?: Uint8Array,
): Promise<void> {
  const body = payload ?? new Uint8Array(0);
  const cap = maxPayload(type);
  if (body.length > cap) {
    throw new ProtocolError(
      `${frameName(type)} payload is ${body.length} bytes, cap is ${cap}`,
    );
  }
  const out = new Uint8Array(HEADER_SIZE + body.length);
  out[0] = type;
  new DataView(out.buffer).setUint32(1, body.length, false);
  out.set(body, HEADER_SIZE);
  await stream.write(out);
}

/** encodeHello builds a HELLO payload: version, secret, then the identity. */
export function encodeHello(
  version: number,
  secret: Uint8Array,
  peerKey: Uint8Array,
): Uint8Array {
  if (secret.length !== SECRET_SIZE) {
    throw new Error(`session secret is ${secret.length} bytes, want ${SECRET_SIZE}`);
  }
  const out = new Uint8Array(1 + SECRET_SIZE + peerKey.length);
  out[0] = version;
  out.set(secret, 1);
  out.set(peerKey, 1 + SECRET_SIZE);
  return out;
}

/** encodeGet builds a GET payload: file index, offset, length. */
export function encodeGet(fileIndex: number, offset: number, length: number): Uint8Array {
  const out = new Uint8Array(20);
  const v = new DataView(out.buffer);
  v.setUint32(0, fileIndex, false);
  v.setBigUint64(4, BigInt(offset), false);
  v.setBigUint64(12, BigInt(length), false);
  return out;
}

/** encodePutBegin builds a PUT_BEGIN payload: UTF-8 name, then the size. */
export function encodePutBegin(name: string, size: number): Uint8Array {
  const nameBytes = new TextEncoder().encode(name);
  const out = new Uint8Array(nameBytes.length + 8);
  out.set(nameBytes, 0);
  new DataView(out.buffer).setBigUint64(nameBytes.length, BigInt(size), false);
  return out;
}

/** One file in a manifest. */
export interface ManifestFile {
  name: string;
  size: number;
  chunk_size: number;
  chunks: string[];
}

export interface Manifest {
  v: number;
  files: ManifestFile[];
  total_size: number;
  mode: "send" | "receive";
}

export const MANIFEST_VERSION = 1;

/** numChunks returns how many chunks a file is divided into. */
export function numChunks(f: ManifestFile): number {
  if (!f.chunk_size) return 0;
  return Math.ceil(f.size / f.chunk_size);
}

/** chunkRange returns the byte range of chunk i within f. */
export function chunkRange(f: ManifestFile, i: number): { offset: number; length: number } {
  const offset = i * f.chunk_size;
  if (offset >= f.size) return { offset: f.size, length: 0 };
  return { offset, length: Math.min(f.chunk_size, f.size - offset) };
}

/**
 * parseManifest validates a manifest before anything acts on it.
 *
 * The manifest is written by the peer and decides how much the page
 * allocates and what it writes to disk, so it is checked here rather than
 * trusted because it arrived over an authenticated tunnel.
 */
export function parseManifest(payload: Uint8Array): Manifest {
  const m = JSON.parse(new TextDecoder().decode(payload)) as Manifest;

  if (m.v !== MANIFEST_VERSION) {
    throw new Error(`manifest version ${m.v}, want ${MANIFEST_VERSION}`);
  }
  if (m.mode !== "send" && m.mode !== "receive") {
    throw new Error(`manifest mode "${m.mode}" is not "send" or "receive"`);
  }
  // Older senders wrote a list with nothing in it as null.
  if (m.mode === "receive") m.files ??= [];
  if (!Array.isArray(m.files)) throw new Error("manifest has no file list");

  let total = 0;
  for (const [i, f] of m.files.entries()) {
    if (!f.name) throw new Error(`file ${i} has an empty name`);
    if (!Number.isSafeInteger(f.size) || f.size < 0) {
      throw new Error(`file ${i} ("${f.name}") has an implausible size`);
    }
    if (m.mode === "send") {
      if (!f.chunk_size || f.chunk_size > MAX_DATA_FRAME) {
        throw new Error(`file ${i} ("${f.name}") has an unusable chunk size`);
      }
      if (f.size === 0) f.chunks ??= [];
      if (f.chunks?.length !== numChunks(f)) {
        throw new Error(
          `file ${i} ("${f.name}") has ${f.chunks?.length ?? 0} chunk hashes, want ${numChunks(f)}`,
        );
      }
    }
    total += f.size;
  }
  if (total !== m.total_size) {
    throw new Error(`manifest total_size is ${m.total_size}, sum of files is ${total}`);
  }
  return m;
}

/** decodeErr renders an ERR frame's message. */
export function decodeErr(payload: Uint8Array): string {
  return new TextDecoder().decode(payload);
}

export function base64ToBytes(s: string): Uint8Array {
  const bin = atob(s.replace(/-/g, "+").replace(/_/g, "/"));
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

export function bytesToBase64Url(b: Uint8Array): string {
  let s = "";
  for (const byte of b) s += String.fromCharCode(byte);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}
