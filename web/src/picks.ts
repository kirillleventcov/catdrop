/**
 * Files chosen to be sent, from a file dialog, a folder dialog, or dropped
 * onto the page.
 */

export interface Pick {
  /** The name it is sent under: a path, if it came in a folder. */
  path: string;
  file: File;
}

/** fromDialog reads what an <input type="file"> holds. */
export function fromDialog(list: Iterable<File>): Pick[] {
  return [...list].map((file) => ({ path: file.webkitRelativePath || file.name, file }));
}

/** Just enough of the entries API, which TypeScript has and Bun does not. */
interface Entry {
  isFile: boolean;
  isDirectory: boolean;
  name: string;
  file?(ok: (f: File) => void, fail: (e: unknown) => void): void;
  createReader?(): { readEntries(ok: (e: Entry[]) => void, fail: (e: unknown) => void): void };
}

/**
 * fromDrop reads what was dropped, folders and all.
 *
 * The transfer is emptied as soon as the drop event is over, so everything
 * is taken from it before the first await.
 */
export async function fromDrop(dt: Dropped): Promise<Pick[]> {
  const roots: (Entry | File)[] = [];
  for (const item of dt.items) {
    if (item.kind !== "file") continue;
    const entry = item.webkitGetAsEntry?.() as Entry | null | undefined;
    const got = entry ?? item.getAsFile();
    if (got) roots.push(got);
  }
  const out: Pick[] = [];
  for (const r of roots) {
    if (r instanceof File) out.push({ path: r.name, file: r });
    else await walk(r, r.name, out);
  }
  return out;
}

/** The part of a DataTransfer that fromDrop needs. */
export interface Dropped {
  items: Iterable<{ kind: string; getAsFile(): File | null; webkitGetAsEntry?(): unknown }>;
}

async function walk(e: Entry, path: string, out: Pick[]): Promise<void> {
  if (e.isFile && e.file) {
    const file = await new Promise<File>((ok, fail) => e.file?.(ok, fail));
    out.push({ path, file });
    return;
  }
  if (!e.isDirectory || !e.createReader) return;
  const reader = e.createReader();
  // It answers a hundred or so at a time, and with none once it is through.
  for (;;) {
    const some = await new Promise<Entry[]>((ok, fail) => reader.readEntries(ok, fail));
    if (some.length === 0) return;
    for (const child of some) await walk(child, `${path}/${child.name}`, out);
  }
}

/** add puts more picks after the ones there, leaving out any already there. */
export function add(have: Pick[], more: Pick[]): Pick[] {
  const key = (p: Pick) => `${p.path}\n${p.file.size}\n${p.file.lastModified}`;
  const seen = new Set(have.map(key));
  const out = [...have];
  for (const p of more) {
    if (seen.has(key(p))) continue;
    seen.add(key(p));
    out.push(p);
  }
  return out;
}

export const totalSize = (picks: Pick[]) => picks.reduce((n, p) => n + p.file.size, 0);
