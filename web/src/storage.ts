/**
 * Where a downloaded file goes in the browser.
 *
 * The good path streams straight to disk through the File System Access API:
 * the page writes each chunk as it arrives, and the write's backpressure
 * stalls the sender rather than the browser.
 *
 * Firefox and Safari have no pickers to choose a place with. There the files
 * are held until the last has arrived and then handed over as one ordinary
 * download: in memory if they are small, and in the site's own private
 * storage on disk if they are not, where the browser has that.
 */
import { bytes } from "./format.ts";
import { baseName, isNested, safePath } from "./names.ts";
import { Problem, SaveFailed } from "./problem.ts";
import type { ManifestFile } from "./wire.ts";
import { crc32, zip } from "./zip.ts";

/** A sink takes one file's verified chunks. */
export interface ChunkSink {
  writeChunk(index: number, data: Uint8Array): Promise<void>;
  /** finish puts the file in place. Nothing is written after it. */
  finish(): Promise<void>;
  /** restart forgets what was written, so that chunk 0 can come again. */
  restart(): Promise<void>;
}

/** What the page shows once everything has arrived. */
export interface Saved {
  /** The folder or file the person chose, by the name they know it under. */
  where?: string;
  /** A download the browser was handed, which it can be handed again. */
  download?: { name: string; url: string };
}

/** Destination is where one offer's files go. sinks match its files. */
export interface Destination {
  sinks: ChunkSink[];
  /** saved is called once, after every sink has finished. */
  saved(): Saved;
}

/**
 * MEMORY_CAP bounds what is held in memory on browsers that cannot write to
 * a folder.
 *
 * 512 MiB is already optimistic on a phone. It applies to the whole offer,
 * not each file, because every file is held until all have arrived.
 */
export const MEMORY_CAP = 512 * 1024 * 1024;

type Picker = {
  showSaveFilePicker?: (opts: { suggestedName: string }) => Promise<FileHandle>;
  showDirectoryPicker?: (opts: { mode: "readwrite"; id?: string }) => Promise<DirHandle>;
};

type Writable = {
  write(data: { type: "write"; position: number; data: Uint8Array }): Promise<void>;
  close(): Promise<void>;
  abort?(): Promise<void>;
};

type FileHandle = {
  name?: string;
  createWritable(opts?: { keepExistingData?: boolean }): Promise<Writable>;
  getFile?(): Promise<File>;
};

type DirHandle = {
  name?: string;
  getFileHandle(name: string, opts?: { create?: boolean }): Promise<FileHandle>;
  getDirectoryHandle(name: string, opts?: { create?: boolean }): Promise<DirHandle>;
  removeEntry?(name: string, opts?: { recursive?: boolean }): Promise<void>;
  keys?(): AsyncIterable<string>;
};

/** canChoosePlace reports whether files can be written where the person says. */
export function canChoosePlace(): boolean {
  const g = globalThis as Picker;
  return typeof g.showSaveFilePicker === "function" && typeof g.showDirectoryPicker === "function";
}

/**
 * needsFolder reports whether an offer is saved into a folder rather than as
 * one file. A name with folders in it always is, even alone, because a save
 * dialog cannot recreate them.
 */
export function needsFolder(files: ManifestFile[]): boolean {
  return files.length > 1 || files.some((f) => isNested(f.name.replace(/\\/g, "/")));
}

/**
 * openDestination picks the place for every offered file, all at once.
 *
 * All at once is forced by the platform, not by taste. The file pickers need
 * a user gesture, and that gesture is spent by the first picker: opening the
 * second file's picker after the first file has finished downloading throws.
 * So a single file gets a save dialog, and anything else one folder dialog,
 * before any byte is requested.
 *
 * Every name is checked with safePath before any dialog opens, so an offer
 * that cannot be saved fails before the user has chosen anything.
 */
export async function openDestination(files: ManifestFile[]): Promise<Destination> {
  const paths = files.map(({ name }) => {
    try {
      return safePath(name);
    } catch (e) {
      throw new Problem("These files cannot be saved safely", (e as Error).message, false);
    }
  });
  if (!canChoosePlace()) return holdForDownload(files, paths);

  const g = globalThis as unknown as Required<Picker>;
  if (!needsFolder(files) && files.length === 1) {
    const handle = await g.showSaveFilePicker({ suggestedName: paths[0] });
    return {
      sinks: [new FileSink(files[0], async () => handle)],
      saved: () => ({ where: handle.name ?? paths[0] }),
    };
  }
  const root = await g.showDirectoryPicker({ mode: "readwrite", id: "catdrop" });
  return {
    sinks: files.map((f, i) => new FileSink(f, () => createIn(root, paths[i]))),
    saved: () => ({ where: root.name }),
  };
}

/**
 * createIn makes the file at a safe path under root. Folders it needs are
 * created, and existing ones reused. A file is made unique rather than
 * overwritten: the name comes from the sender, and a transfer should not be
 * able to replace something the recipient already had.
 */
async function createIn(root: DirHandle, path: string): Promise<FileHandle> {
  const parts = path.split("/");
  const name = parts.pop() as string;
  let dir = root;
  for (const part of parts) dir = await dir.getDirectoryHandle(part, { create: true });
  const taken = async (n: string) => {
    try {
      await dir.getFileHandle(n);
      return true;
    } catch (e) {
      // A folder of that name takes it as much as a file does.
      return (e as Error)?.name === "TypeMismatchError";
    }
  };
  return dir.getFileHandle(await uniqueName(name, taken), { create: true });
}

/** uniqueName returns name, or "name (2)", "name (3)"... if it is taken. */
async function uniqueName(name: string, taken: (n: string) => boolean | Promise<boolean>): Promise<string> {
  if (!(await taken(name))) return name;
  const dot = name.lastIndexOf(".");
  const stem = dot > 0 ? name.slice(0, dot) : name;
  const ext = dot > 0 ? name.slice(dot) : "";
  for (let i = 2; i < 10_000; i++) {
    const candidate = `${stem} (${i})${ext}`;
    if (!(await taken(candidate))) return candidate;
  }
  throw new Error(`Too many files named like “${name}” in that folder.`);
}

/**
 * FileSink writes chunks straight to a file.
 *
 * The file is created when its first byte arrives, not before: a transfer
 * stopped halfway leaves no row of empty files behind. The browser writes to
 * a copy and puts it in place on finish, so a file is whole or not there.
 */
export class FileSink implements ChunkSink {
  private handle: FileHandle | undefined;
  private writable: Writable | undefined;

  constructor(
    private file: Pick<ManifestFile, "name" | "chunk_size">,
    private create: () => Promise<FileHandle>,
  ) {}

  private async open(): Promise<Writable> {
    if (!this.writable) {
      this.handle ??= await this.create();
      // Not keepExistingData: the handle is either a file the user just chose
      // to overwrite, or one this page created. Starting empty means a shorter
      // file never inherits a longer predecessor's tail.
      this.writable = await this.handle.createWritable({ keepExistingData: false });
    }
    return this.writable;
  }

  async writeChunk(index: number, data: Uint8Array): Promise<void> {
    try {
      const w = await this.open();
      // Positioned, so that a chunk lands in its own place whatever came
      // before it.
      await w.write({ type: "write", position: index * this.file.chunk_size, data });
    } catch (e) {
      throw new SaveFailed(baseName(this.file.name), e);
    }
  }

  async finish(): Promise<void> {
    try {
      await (await this.open()).close();
    } catch (e) {
      throw new SaveFailed(baseName(this.file.name), e);
    }
  }

  async restart(): Promise<void> {
    const w = this.writable;
    this.writable = undefined;
    try {
      await w?.abort?.();
    } catch {
      /* it had failed already */
    }
  }

  /** blob is the finished file, still on disk. */
  async blob(): Promise<Blob> {
    if (!this.handle?.getFile) throw new Error("the file is not there to read back");
    return this.handle.getFile();
  }
}

/** MemorySink holds a file as it arrives. */
export class MemorySink implements ChunkSink {
  private parts: Uint8Array[] = [];
  private whole: Blob | undefined;

  async writeChunk(index: number, data: Uint8Array): Promise<void> {
    this.parts[index] = data;
  }

  async finish(): Promise<void> {
    // From here on the browser may keep it anywhere it likes, and the page
    // no longer holds a copy of its own.
    this.whole = new Blob(this.parts as BlobPart[]);
    this.parts = [];
  }

  async restart(): Promise<void> {
    this.parts = [];
  }

  async blob(): Promise<Blob> {
    if (!this.whole) throw new Error("the file is not finished");
    return this.whole;
  }
}

/**
 * holdForDownload keeps the files until all are there, then hands the browser
 * one download: the file itself if there is only one, and otherwise a ZIP
 * archive, which keeps the folders and needs one permission and not twenty.
 */
async function holdForDownload(files: ManifestFile[], paths: string[]): Promise<Destination> {
  const total = files.reduce((n, f) => n + f.size, 0);
  const inner = total <= MEMORY_CAP ? files.map(() => new MemorySink()) : await onPrivateDisk(files, total);
  const single = files.length === 1;
  const held = inner.map((s, i) => new Held(s, files[i], !single));
  let blob: Blob | undefined;

  const last = held.at(-1);
  if (last) {
    // The last file to finish assembles the download, so that anything that
    // goes wrong in it counts as failing to save.
    last.after = async () => {
      if (single) {
        blob = await held[0].inner.blob();
        return;
      }
      const names = await uniquePaths(paths);
      const entries = [];
      for (const [i, h] of held.entries()) {
        entries.push({ name: names[i], data: await h.inner.blob(), crc: h.crc });
      }
      blob = zip(entries);
    };
  }
  return {
    sinks: held,
    saved: () => {
      if (!blob) return {};
      const name = single ? baseName(paths[0]) : `${archiveName(paths)}.zip`;
      const download = { name, url: URL.createObjectURL(blob) };
      handOver(download);
      return { download };
    },
  };
}

/** Held is a sink whose checksum is kept as it goes, for the archive. */
class Held implements ChunkSink {
  crc = 0;
  after: (() => Promise<void>) | undefined;

  constructor(
    readonly inner: MemorySink | FileSink,
    private file: ManifestFile,
    private archived: boolean,
  ) {}

  async writeChunk(index: number, data: Uint8Array): Promise<void> {
    await this.inner.writeChunk(index, data);
    // Chunks come in order: a resumed transfer asks from the first one that
    // is missing, and a restarted one from the start.
    if (this.archived) this.crc = crc32(this.crc, data);
  }

  async finish(): Promise<void> {
    await this.inner.finish();
    try {
      await this.after?.();
    } catch (e) {
      throw new SaveFailed(baseName(this.file.name), e);
    }
  }

  async restart(): Promise<void> {
    this.crc = 0;
    await this.inner.restart();
  }
}

/** handOver gives the browser a file to put with its downloads. */
export function handOver(d: { name: string; url: string }): void {
  const a = document.createElement("a");
  a.href = d.url;
  a.download = d.name;
  a.click();
}

/** archiveName calls an archive after the folder in it, if there is one. */
export function archiveName(paths: string[]): string {
  const tops = new Set(paths.map((p) => (isNested(p) ? p.slice(0, p.indexOf("/")) : "")));
  const [top] = tops;
  return tops.size === 1 && top ? top : "catdrop";
}

/** uniquePaths renames what safePath made alike, as saving to disk would. */
async function uniquePaths(paths: string[]): Promise<string[]> {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const p of paths) {
    const dir = p.slice(0, p.length - baseName(p).length);
    // Without regard to case, because whoever unpacks it may be on a disk
    // that has none.
    const name = await uniqueName(baseName(p), (n) => seen.has((dir + n).toLowerCase()));
    seen.add((dir + name).toLowerCase());
    out.push(dir + name);
  }
  return out;
}

/** PRIVATE_PREFIX names this site's own folders in its private storage. */
const PRIVATE_PREFIX = "catdrop-";

/**
 * onPrivateDisk makes sinks in the origin's private file system, which is on
 * disk and so not bound by memory, or explains why there can be none.
 *
 * What is written there would outlive the page. A lock held for as long as
 * the page lives says which folders are in use, and every visit clears out
 * the others.
 */
async function onPrivateDisk(files: ManifestFile[], total: number): Promise<FileSink[]> {
  const tooBig = new Problem(
    "This is too much for this browser",
    `It cannot save straight to a folder, and has no room to hold ${bytes(total)} until all of it is here. ` +
      "Ask the sender for a new invitation, and open that in Chrome or Edge, or with the catdrop program.",
    false,
  );
  try {
    const root = await privateRoot();
    if (!root || !navigator.locks) throw tooBig;
    await sweepPrivate();
    const room = await navigator.storage.estimate();
    if ((room.quota ?? 0) - (room.usage ?? 0) < total * 1.02) throw tooBig;

    const name = PRIVATE_PREFIX + crypto.randomUUID();
    await new Promise<void>((held) => {
      void navigator.locks.request(name, () => {
        held();
        return new Promise(() => {}); // until the page is gone
      });
    });
    const dir = await root.getDirectoryHandle(name, { create: true });
    return files.map((f, i) => new FileSink(f, () => dir.getFileHandle(String(i), { create: true })));
  } catch {
    throw tooBig;
  }
}

async function privateRoot(): Promise<DirHandle | undefined> {
  const g = globalThis as { FileSystemFileHandle?: { prototype: object } };
  if (!g.FileSystemFileHandle || !("createWritable" in g.FileSystemFileHandle.prototype)) return undefined;
  return (await navigator.storage?.getDirectory?.()) as unknown as DirHandle | undefined;
}

/** sweepPrivate deletes what pages that are gone left in private storage. */
export async function sweepPrivate(): Promise<void> {
  try {
    const root = await privateRoot();
    if (!root?.keys || !root.removeEntry || !navigator.locks) return;
    const inUse = new Set((await navigator.locks.query()).held?.map((l) => l.name));
    for await (const name of root.keys()) {
      if (name.startsWith(PRIVATE_PREFIX) && !inUse.has(name)) await root.removeEntry(name, { recursive: true });
    }
  } catch {
    /* no private storage here, or none that will let us tidy it */
  }
}
