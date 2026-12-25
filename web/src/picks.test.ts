import { describe, expect, test } from "bun:test";
import { add, fromDialog, fromDrop, totalSize } from "./picks.ts";

const file = (name: string, text = name) => new File([text], name, { lastModified: 1 });

/** A folder as a browser gives it, a few entries at a time. */
function folder(name: string, children: object[], atOnce = 2) {
  return {
    isFile: false,
    isDirectory: true,
    name,
    createReader() {
      const left = [...children];
      return { readEntries: (ok: (e: object[]) => void) => ok(left.splice(0, atOnce)) };
    },
  };
}
const leaf = (name: string) => ({
  isFile: true,
  isDirectory: false,
  name,
  file: (ok: (f: File) => void) => ok(file(name)),
});
const item = (entry: unknown, f: File | null = null) => ({
  kind: "file",
  getAsFile: () => f,
  webkitGetAsEntry: () => entry,
});

describe("fromDrop", () => {
  test("reads folders to the bottom, past the first batch of entries", async () => {
    const tree = folder("trip", [leaf("a"), leaf("b"), leaf("c"), folder("2026", [leaf("d")]), leaf("e")]);
    const picks = await fromDrop({ items: [item(tree), item(leaf("notes.txt"))] });
    expect(picks.map((p) => p.path)).toEqual(["trip/a", "trip/b", "trip/c", "trip/2026/d", "trip/e", "notes.txt"]);
  });

  test("takes everything before the drop is over", async () => {
    let over = false;
    const late = {
      kind: "file",
      getAsFile: () => (over ? null : file("b")),
      webkitGetAsEntry: () => null,
    };
    const reading = fromDrop({ items: [item(folder("x", [leaf("a")])), late] });
    over = true;
    expect((await reading).map((p) => p.path)).toEqual(["x/a", "b"]);
  });

  test("leaves out what is no file, such as dragged text", async () => {
    expect(await fromDrop({ items: [{ kind: "string", getAsFile: () => null }] })).toEqual([]);
  });

  test("works where folders are not known", async () => {
    const picks = await fromDrop({ items: [{ kind: "file", getAsFile: () => file("a") }] });
    expect(picks.map((p) => p.path)).toEqual(["a"]);
  });
});

test("fromDialog keeps the path of a file chosen with its folder", () => {
  const inFolder = Object.defineProperty(file("a.jpg"), "webkitRelativePath", { value: "trip/a.jpg" });
  expect(fromDialog([inFolder, file("b.jpg")]).map((p) => p.path)).toEqual(["trip/a.jpg", "b.jpg"]);
});

test("add leaves out what is there already, and only that", () => {
  const a = { path: "a", file: file("a") };
  const changed = { path: "a", file: file("a", "longer than before") };
  const elsewhere = { path: "x/a", file: file("a") };
  const all = add([a], [{ path: "a", file: file("a") }, changed, elsewhere, elsewhere]);
  expect(all).toEqual([a, changed, elsewhere]);
  expect(totalSize(all)).toBe(1 + 18 + 1);
});
