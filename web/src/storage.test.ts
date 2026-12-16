import { afterEach, describe, expect, test } from "bun:test";
import { MemorySink, openSinks } from "./storage.ts";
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

  async createWritable() {
    return {
      write: async (w: { type: "write"; position: number; data: Uint8Array } | Uint8Array) => {
        if (!(w instanceof Uint8Array)) this.writes.push({ position: w.position, data: w.data });
      },
      close: async () => {
        this.closed = true;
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

describe("openSinks", () => {
  test("a single nested file gets the folder picker and its folders", async () => {
    const root = new FakeDir();
    const calls = installPickers(root);
    const sinks = await openSinks([file("album/2024/a.jpg")]);
    expect(calls).toEqual({ save: [], dir: 1 });
    expect(sinks.length).toBe(1);
    expect(root.at("album/2024/a.jpg")).toBeInstanceOf(FakeFile);

    await sinks[0].writeChunk(0, new Uint8Array([1, 2, 3]));
    await sinks[0].finish();
    const f = root.at("album/2024/a.jpg") as FakeFile;
    expect(f.writes.length).toBe(1);
    expect(f.closed).toBe(true);
  });

  test("a tree merges into existing folders and never overwrites a file", async () => {
    const root = new FakeDir();
    const existing = await (await root.getDirectoryHandle("album", { create: true })).getFileHandle(
      "cover.jpg",
      { create: true },
    );
    const calls = installPickers(root);
    const sinks = await openSinks([
      file("album/cover.jpg"),
      file("album/2024/a.jpg"),
      file("album/2024/b.jpg"),
      file("notes.txt"),
    ]);
    expect(calls).toEqual({ save: [], dir: 1 });
    expect(sinks.length).toBe(4);
    expect(root.at("album/cover.jpg")).toBe(existing);
    expect(root.at("album/cover (2).jpg")).toBeInstanceOf(FakeFile);
    expect(root.at("album/2024/a.jpg")).toBeInstanceOf(FakeFile);
    expect(root.at("album/2024/b.jpg")).toBeInstanceOf(FakeFile);
    expect(root.at("notes.txt")).toBeInstanceOf(FakeFile);
  });

  test("names are made safe the way the Go client makes them", async () => {
    const root = new FakeDir();
    installPickers(root);
    await openSinks([file("album\\.hidden/CON.txt"), file("a:b/x.")]);
    expect(root.at("album/_.hidden/_CON.txt")).toBeInstanceOf(FakeFile);
    expect(root.at("a_b/x")).toBeInstanceOf(FakeFile);
  });

  test("an unsafe name fails before any picker opens", async () => {
    const root = new FakeDir();
    const calls = installPickers(root);
    await expect(openSinks([file("ok.txt"), file("../../.bashrc")])).rejects.toThrow(
      /outside the folder you chose/,
    );
    await expect(openSinks([file("a/ /b")])).rejects.toThrow(/names nothing/);
    expect(calls).toEqual({ save: [], dir: 0 });
    expect(root.entries.size).toBe(0);
  });

  test("a single flat file still gets the save picker", async () => {
    const calls = installPickers(new FakeDir());
    await openSinks([file("report.pdf ")]);
    expect(calls).toEqual({ save: ["report.pdf"], dir: 0 });
  });

  test("without pickers, nested names download under their last component", async () => {
    const sinks = await openSinks([file("album/2024/a.jpg"), file("b.jpg")]);
    expect(sinks.map((s) => (s instanceof MemorySink ? (s as unknown as { name: string }).name : ""))).toEqual([
      "a.jpg",
      "b.jpg",
    ]);
  });
});
