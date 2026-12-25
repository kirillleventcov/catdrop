import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { crc32 } from "./zip.ts";
import { SaveFailed } from "./problem.ts";
import { MEMORY_CAP, archiveName, openDestination } from "./storage.ts";
import { unzip } from "./unzip.testing.ts";
import type { ManifestFile } from "./wire.ts";

/**
 * A stand-in for the File System Access API: just enough of it to see which
 * picker opened and what was created where. Like the real one, it refuses a
 * name that is not a single component, so a path that slipped through
 * unsplit would fail here too.
 */
class FakeFile {
  writes: { position: number; data: Uint8Array }[] = [];
  closed = false;
  aborted = false;
  /** Set to make the disk full. */
  full = false;

  async createWritable() {
    return {
      write: async (w: { type: "write"; position: number; data: Uint8Array } | Uint8Array) => {
        if (this.full) throw new DOMException("no room", "QuotaExceededError");
        if (!(w instanceof Uint8Array)) this.writes.push({ position: w.position, data: w.data });
      },
      close: async () => {
        this.closed = true;
      },
      abort: async () => {
        this.aborted = true;
      },
    };
  }
}

class FakeDir {
  entries = new Map<string, FakeDir | FakeFile>();

  private static check(name: string) {
    if (name === "" || name === "." || name === ".." || /[/\\]/.test(name)) {
      throw new TypeError(`Name is not allowed: ${JSON.stringify(name)}`);
    }
  }

  async getFileHandle(name: string, opts?: { create?: boolean }): Promise<FakeFile> {
    FakeDir.check(name);
    const e = this.entries.get(name);
    if (e instanceof FakeFile) return e;
    if (e) throw new TypeError("TypeMismatchError");
    if (!opts?.create) throw new Error("NotFoundError");
    const f = new FakeFile();
    this.entries.set(name, f);
    return f;
  }

  async getDirectoryHandle(name: string, opts?: { create?: boolean }): Promise<FakeDir> {
    FakeDir.check(name);
    const e = this.entries.get(name);
    if (e instanceof FakeDir) return e;
    if (e) throw new TypeError("TypeMismatchError");
    if (!opts?.create) throw new Error("NotFoundError");
    const d = new FakeDir();
    this.entries.set(name, d);
    return d;
  }

  /** at walks a slash-separated path. */
  at(path: string): FakeDir | FakeFile | undefined {
    let cur: FakeDir | FakeFile | undefined = this;
    for (const part of path.split("/")) {
      if (!(cur instanceof FakeDir)) return undefined;
      cur = cur.entries.get(part);
    }
    return cur;
  }
}

type Calls = { save: string[]; dir: number };

/** installPickers puts fake pickers on globalThis, as Chromium has them. */
function installPickers(root: FakeDir): Calls {
  const calls: Calls = { save: [], dir: 0 };
  const g = globalThis as Record<string, unknown>;
  g.showSaveFilePicker = async (opts: { suggestedName: string }) => {
    calls.save.push(opts.suggestedName);
    return new FakeFile();
  };
  g.showDirectoryPicker = async () => {
    calls.dir++;
    return root;
  };
  return calls;
}

afterEach(() => {
  const g = globalThis as Record<string, unknown>;
  delete g.showSaveFilePicker;
  delete g.showDirectoryPicker;
});

function file(name: string, size = 10): ManifestFile {
  return { name, size, chunk_size: 1 << 20, chunks: size ? ["00"] : [] };
}

const chunk = (s: string) => new TextEncoder().encode(s);

describe("openDestination, where a place can be chosen", () => {
  test("a single nested file gets the folder picker and its folders", async () => {
    const root = new FakeDir();
    const calls = installPickers(root);
    const to = await openDestination([file("album/2024/a.jpg")]);
    expect(calls).toEqual({ save: [], dir: 1 });
    expect(to.sinks.length).toBe(1);

    await to.sinks[0].writeChunk(0, chunk("abc"));
    await to.sinks[0].finish();
    const f = root.at("album/2024/a.jpg") as FakeFile;
    expect(f.writes.length).toBe(1);
    expect(f.closed).toBe(true);
    expect(to.saved().download).toBeUndefined();
  });

  test("nothing is made on disk until its first byte is there", async () => {
    const root = new FakeDir();
    installPickers(root);
    const to = await openDestination([file("a.txt"), file("b.txt"), file("empty", 0)]);
    expect(root.entries.size).toBe(0);
    await to.sinks[0].writeChunk(0, chunk("a"));
    expect([...root.entries.keys()]).toEqual(["a.txt"]);
    // An empty file has no first byte, and still has to be there.
    await to.sinks[2].finish();
    expect([...root.entries.keys()]).toEqual(["a.txt", "empty"]);
  });

  test("a tree merges into existing folders and never overwrites a file", async () => {
    const root = new FakeDir();
    const album = await root.getDirectoryHandle("album", { create: true });
    const existing = await album.getFileHandle("cover.jpg", { create: true });
    const calls = installPickers(root);
    const names = ["album/cover.jpg", "album/2024/a.jpg", "album/2024/b.jpg", "notes.txt"];
    const to = await openDestination(names.map((n) => file(n)));
    for (const s of to.sinks) await s.finish();
    expect(calls).toEqual({ save: [], dir: 1 });
    expect(root.at("album/cover.jpg")).toBe(existing);
    expect(existing.closed).toBe(false);
    for (const n of ["album/cover (2).jpg", "album/2024/a.jpg", "album/2024/b.jpg", "notes.txt"]) {
      expect(root.at(n)).toBeInstanceOf(FakeFile);
    }
  });

  test("names are made safe the way the Go client makes them", async () => {
    const root = new FakeDir();
    installPickers(root);
    const to = await openDestination([file("album\\.hidden/CON.txt"), file("a:b/x.")]);
    for (const s of to.sinks) await s.finish();
    expect(root.at("album/_.hidden/_CON.txt")).toBeInstanceOf(FakeFile);
    expect(root.at("a_b/x")).toBeInstanceOf(FakeFile);
  });

  test("an unsafe name fails before any picker opens", async () => {
    const root = new FakeDir();
    const calls = installPickers(root);
    const bad = openDestination([file("ok.txt"), file("../../.bashrc")]);
    await expect(bad).rejects.toThrow(/outside the folder you chose/);
    await expect(bad).rejects.toMatchObject({ name: "Problem", retry: false });
    await expect(openDestination([file("a/ /b")])).rejects.toThrow(/names nothing/);
    expect(calls).toEqual({ save: [], dir: 0 });
    expect(root.entries.size).toBe(0);
  });

  test("a single flat file still gets the save picker", async () => {
    const calls = installPickers(new FakeDir());
    await openDestination([file("report.pdf ")]);
    expect(calls).toEqual({ save: ["report.pdf"], dir: 0 });
  });

  test("a write that fails names the file, and restarting writes it anew", async () => {
    const root = new FakeDir();
    installPickers(root);
    const to = await openDestination([file("x/film.mp4")]);
    await to.sinks[0].writeChunk(0, chunk("abc"));
    const f = root.at("x/film.mp4") as FakeFile;
    f.full = true;
    const failed = to.sinks[0].writeChunk(1, chunk("def"));
    await expect(failed).rejects.toBeInstanceOf(SaveFailed);
    await expect(failed).rejects.toMatchObject({ file: "film.mp4" });
    f.full = false;
    await to.sinks[0].restart();
    expect(f.aborted).toBe(true);
    await to.sinks[0].writeChunk(0, chunk("abc"));
    await to.sinks[0].finish();
    // Written to the same file, and not to a "film (2).mp4" beside it.
    expect([...(root.at("x") as FakeDir).entries.keys()]).toEqual(["film.mp4"]);
  });
});

describe("openDestination, where it cannot", () => {
  /** The downloads the page hands over, by the name they are given. */
  const handed: { name: string; blob: Blob }[] = [];
  const real = URL.createObjectURL;
  let last: Blob;
  const g = globalThis as Record<string, unknown>;

  beforeEach(() => {
    handed.length = 0;
    URL.createObjectURL = (b: Blob | MediaSource) => {
      last = b as Blob;
      return "blob:x";
    };
    g.document = {
      createElement: () => {
        const a = { href: "", download: "", click: () => handed.push({ name: a.download, blob: last }) };
        return a;
      },
    };
  });
  afterEach(() => {
    URL.createObjectURL = real;
    delete g.document;
  });

  test("one file is handed over as itself, once it is whole", async () => {
    const to = await openDestination([{ ...file("album/a.txt"), chunk_size: 3 }]);
    await to.sinks[0].writeChunk(0, chunk("abc"));
    await to.sinks[0].writeChunk(1, chunk("de"));
    expect(handed).toEqual([]);
    await to.sinks[0].finish();
    expect(to.saved().download?.name).toBe("a.txt");
    expect(handed.map((h) => h.name)).toEqual(["a.txt"]);
    expect(await handed[0].blob.text()).toBe("abcde");
  });

  test("several come as one archive, folders and all, with no two names alike", async () => {
    const files = ["trip/a.txt", "trip/day 1/b.txt", "trip/A.TXT", "trip/empty"];
    const to = await openDestination(files.map((n) => file(n)));
    for (const [i, s] of to.sinks.entries()) {
      if (i < 3) await s.writeChunk(0, chunk(`file ${i}`));
      await s.finish();
    }
    expect(to.saved().download?.name).toBe("trip.zip");
    const inside = await unzip(handed[0].blob);
    expect(inside.map((e) => e.name)).toEqual(["trip/a.txt", "trip/day 1/b.txt", "trip/A (2).TXT", "trip/empty"]);
    expect(inside.map((e) => new TextDecoder().decode(e.data))).toEqual(["file 0", "file 1", "file 2", ""]);
    for (const e of inside) expect(e.crc).toBe(crc32(0, e.data));
  });

  test("a file that started over has the checksum of what it holds now", async () => {
    const to = await openDestination([file("a"), file("b")]);
    await to.sinks[0].writeChunk(0, chunk("half of it"));
    await to.sinks[0].restart();
    await to.sinks[0].writeChunk(0, chunk("whole"));
    for (const s of to.sinks) await s.finish();
    to.saved();
    const [a] = await unzip(handed[0].blob);
    expect(new TextDecoder().decode(a.data)).toBe("whole");
    expect(a.crc).toBe(crc32(0, a.data));
  });

  test("more than memory can take is turned down before anything is fetched", async () => {
    // No private storage here either.
    await expect(openDestination([file("film.mkv", MEMORY_CAP + 1)])).rejects.toMatchObject({
      title: "This is too much for this browser",
      retry: false,
    });
  });

  test("an archive is called after the folder in it, if there is one", () => {
    expect(archiveName(["trip/a", "trip/b/c"])).toBe("trip");
    expect(archiveName(["trip/a", "b"])).toBe("catdrop");
    expect(archiveName(["a", "b"])).toBe("catdrop");
    expect(archiveName(["x/a", "y/a"])).toBe("catdrop");
  });
});
