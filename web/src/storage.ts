/**
 * Where a downloaded file goes in the browser.
 *
 * Files above a few hundred MB cannot be held in memory, so the good path
 * streams straight to disk through the File System Access API: the page
 * writes each chunk as it arrives, and the write's backpressure stalls the
 * sender rather than the browser.
 *
 * Firefox and Safari have no showSaveFilePicker. There the only option is to
 * accumulate in memory and hand over a Blob at the end, which is capped
 * deliberately rather than left to fail as an out-of-memory crash partway
 * through a large transfer.
 */
import { baseName, isNested, safePath } from "./names.ts";
import type { ManifestFile } from "./wire.ts";

/** A sink that accepts verified chunks in any order. */
export interface ChunkSink {
  writeChunk(index: number, data: Uint8Array): Promise<void>;
  finish(): Promise<void>;
  abort(): Promise<void>;
}

/**
 * MEMORY_FALLBACK_CAP bounds a transfer on browsers without streaming saves.
 *
 * 512 MiB is already optimistic on a phone. Refusing up front is much better
 * than dying at 90% with the tab out of memory and the invitation consumed.
 * It applies to the whole offer, not each file: every file is held until its
 * own download link is handed over, and they are downloaded back to back.
 */
export const MEMORY_FALLBACK_CAP = 512 * 1024 * 1024;

type Picker = {
  showSaveFilePicker?: (opts: { suggestedName: string }) => Promise<FileSystemFileHandle>;
  showDirectoryPicker?: (opts: { mode: "readwrite" }) => Promise<FileSystemDirectoryHandle>;
};

/** streamingSupported reports whether files can be written straight to disk. */
export function streamingSupported(): boolean {
  const g = globalThis as Picker;
  return typeof g.showSaveFilePicker === "function" && typeof g.showDirectoryPicker === "function";
}

type FileSystemWritableFileStream = {
  write(data: { type: "write"; position: number; data: Uint8Array } | Uint8Array): Promise<void>;
  close(): Promise<void>;
};

type FileSystemFileHandle = {
  createWritable(opts?: { keepExistingData?: boolean }): Promise<FileSystemWritableFileStream>;
};

type FileSystemDirectoryHandle = {
  getFileHandle(name: string, opts?: { create?: boolean }): Promise<FileSystemFileHandle>;
  getDirectoryHandle(name: string, opts?: { create?: boolean }): Promise<FileSystemDirectoryHandle>;
};

/**
 * FileSink writes chunks straight to a file the user picked.
 *
 * Writes are positioned, so chunks arriving out of order (a resumed transfer
 * fetching only the gaps) land in the right place without buffering the file.
 */
export class FileSink implements ChunkSink {
  private constructor(
    private writable: FileSystemWritableFileStream,
    private chunkSize: number,
  ) {}

  static async fromHandle(handle: FileSystemFileHandle, chunkSize: number): Promise<FileSink> {
    // Not keepExistingData: the handle is either a file the user just chose
    // to overwrite, or one this page created. Starting empty means a shorter
    // file never inherits a longer predecessor's tail.
    const writable = await handle.createWritable({ keepExistingData: false });
    return new FileSink(writable, chunkSize);
  }

  async writeChunk(index: number, data: Uint8Array): Promise<void> {
    await this.writable.write({ type: "write", position: index * this.chunkSize, data });
  }

  async finish(): Promise<void> {
    await this.writable.close();
  }

  async abort(): Promise<void> {
    // Closing leaves whatever was written in place. The user chose that path;
    // deleting their file on an error would be a worse surprise.
    try {
      await this.writable.close();
    } catch {
      /* already closed */
    }
  }
}

/**
 * MemorySink accumulates a file and hands it over as a download at the end.
 * A browser download has no folders, so a nested name is saved under its
 * last component.
 */
export class MemorySink implements ChunkSink {
  private parts: (Uint8Array | undefined)[];
  private done = false;

  constructor(
    private name: string,
    chunkCount: number,
  ) {
    this.parts = new Array(chunkCount);
  }

  async writeChunk(index: number, data: Uint8Array): Promise<void> {
    this.parts[index] = data;
  }

  async finish(): Promise<void> {
    if (this.done) return;
    this.done = true;
    // Copy each part into its own ArrayBuffer-backed view: TypeScript's Blob
    // signature rejects a Uint8Array that might be backed by a SharedArrayBuffer.
    const parts = this.parts
      .filter((p): p is Uint8Array => p !== undefined)
      .map((p) => p.slice().buffer as ArrayBuffer);
    const blob = new Blob(parts);
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = this.name;
    a.click();
    // Revoking immediately can cancel the download in some browsers.
    setTimeout(() => URL.revokeObjectURL(url), 60_000);
  }

  async abort(): Promise<void> {
    this.parts = [];
  }
}

/**
 * openSinks picks a destination for every offered file, all at once.
 *
 * All at once is forced by the platform, not by taste. The file pickers need
 * a user gesture, and that gesture is spent by the first picker: opening the
 * second file's picker after the first file has finished downloading throws.
 * So a single file gets a save dialog, and several files get one directory
 * dialog and a file each inside it, both before any byte is requested. A
 * name with folders in it, from a sent directory, always gets the directory
 * dialog, even alone, because a save dialog cannot recreate the folders.
 *
 * Every name is checked with safePath before any dialog opens, so an offer
 * that cannot be saved fails before the user has chosen anything. Folders a
 * name needs are created inside the chosen one, and existing folders are
 * reused. Files are made unique rather than overwritten: the name comes from
 * the sender, and a transfer should not be able to replace something the
 * recipient already had.
 */
export async function openSinks(files: ManifestFile[]): Promise<ChunkSink[]> {
  if (files.length === 0) return [];
  const paths = files.map((f) => safePath(f.name));

  if (!streamingSupported()) {
    const total = files.reduce((n, f) => n + f.size, 0);
    if (total > MEMORY_FALLBACK_CAP) {
      throw new Error(
        `This browser cannot save large files directly to disk, so catdrop has to hold ` +
          `everything in memory, and this transfer is ${(total / (1 << 20)).toFixed(0)} MB. ` +
          `Use the catdrop command-line client, or a Chromium-based browser.`,
      );
    }
    return files.map((f, i) => new MemorySink(baseName(paths[i]), Math.ceil(f.size / f.chunk_size)));
  }

  const g = globalThis as unknown as Required<Picker>;
  if (files.length === 1 && !isNested(paths[0])) {
    const handle = await g.showSaveFilePicker({ suggestedName: paths[0] });
    return [await FileSink.fromHandle(handle, files[0].chunk_size)];
  }

  const root = await g.showDirectoryPicker({ mode: "readwrite" });
  const sinks: ChunkSink[] = [];
  for (const [i, f] of files.entries()) {
    const parts = paths[i].split("/");
    const name = parts.pop() as string;
    let dir = root;
    for (const part of parts) {
      dir = await dir.getDirectoryHandle(part, { create: true });
    }
    const handle = await dir.getFileHandle(await uniqueName(dir, name), { create: true });
    sinks.push(await FileSink.fromHandle(handle, f.chunk_size));
  }
  return sinks;
}

/** uniqueName returns name, or "name (2)", "name (3)"... if taken in dir. */
async function uniqueName(dir: FileSystemDirectoryHandle, name: string): Promise<string> {
  const exists = async (n: string) => {
    try {
      await dir.getFileHandle(n);
      return true;
    } catch {
      return false;
    }
  };
  if (!(await exists(name))) return name;
  const dot = name.lastIndexOf(".");
  const stem = dot > 0 ? name.slice(0, dot) : name;
  const ext = dot > 0 ? name.slice(dot) : "";
  for (let i = 2; i < 1000; i++) {
    const candidate = `${stem} (${i})${ext}`;
    if (!(await exists(candidate))) return candidate;
  }
  throw new Error(`Too many files named like "${name}" in that folder.`);
}
