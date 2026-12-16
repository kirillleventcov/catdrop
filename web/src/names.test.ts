import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { baseName, isNested, safePath } from "./names.ts";

const vectors = JSON.parse(
  readFileSync(`${import.meta.dir}/../../testdata/path-vectors.json`, { encoding: "utf8" }),
) as { paths: { in: string; out: string | null }[] };

describe("safePath", () => {
  test("matches the vectors dropfs.SafePath is checked against", () => {
    expect(vectors.paths.length).toBeGreaterThan(0);
    for (const c of vectors.paths) {
      if (c.out === null) {
        expect(() => safePath(c.in), JSON.stringify(c.in)).toThrow();
      } else {
        expect(safePath(c.in), JSON.stringify(c.in)).toBe(c.out);
      }
    }
  });

  test("says why a traversal is refused", () => {
    expect(() => safePath("../../.ssh/authorized_keys")).toThrow(/outside the folder you chose/);
    expect(() => safePath("a/‮../b")).toThrow(/names nothing/);
  });

  test("refuses text that is not well formed", () => {
    expect(() => safePath("a\ud800b")).toThrow(/not valid text/);
  });
});

test("isNested and baseName", () => {
  expect(isNested("a.jpg")).toBe(false);
  expect(isNested("photos/a.jpg")).toBe(true);
  expect(baseName("photos/2024/a.jpg")).toBe("a.jpg");
  expect(baseName("a.jpg")).toBe("a.jpg");
});
