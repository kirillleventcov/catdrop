import { describe, expect, test } from "bun:test";
import { ConnectionLost, Problem, Refused, SaveFailed, explain, isCancelled } from "./problem.ts";

const coded = (code: string) => Object.assign(new Error("inner words"), { code });

describe("explain", () => {
  test("knows what trying again can help with", () => {
    const cases: [unknown, string, boolean][] = [
      [coded("unreachable"), "The sender is not answering", true],
      [coded("invitation"), "This invitation is damaged", false],
      [new ConnectionLost(), "The connection was lost", true],
      [new ConnectionLost(undefined, true), "The sender has stopped", true],
      [new Refused("unauthorized"), "This invitation is taken", false],
      [new Refused("file changed while being sent"), "The file changed on the sender's computer", true],
      [new Refused("write failed"), "They could not save it", true],
      [new Refused("unacceptable filename"), "They cannot save a file by that name", false],
      [new Refused("something new"), "The sender said no", true],
      [new SaveFailed("a.iso", new DOMException("", "QuotaExceededError")), "There is not enough room", true],
      [new SaveFailed("a.iso", new DOMException("", "NotAllowedError")), "The browser was not allowed to save", true],
      [new SaveFailed("a.iso", new DOMException("", "NotFoundError")), "The folder is gone", true],
      [new SaveFailed("a.iso", new Error("odd")), "A file could not be saved", true],
      [new TypeError("x is undefined"), "Something went wrong", true],
    ];
    for (const [e, title, retry] of cases) expect(explain(e)).toMatchObject({ title, retry });
  });

  test("keeps the words of what nobody foresaw, and ends them once", () => {
    expect(explain(new Error("chunk 3 is odd.")).message).toBe("chunk 3 is odd.");
    expect(explain("just text").message).toBe("just text.");
  });

  test("leaves a Problem as it is", () => {
    const p = new Problem("a", "b", false);
    expect(explain(p)).toBe(p);
  });
});

test("isCancelled is a closed dialog, and nothing else", () => {
  expect(isCancelled(new DOMException("", "AbortError"))).toBe(true);
  expect(isCancelled(new DOMException("", "NotAllowedError"))).toBe(false);
  expect(isCancelled(undefined)).toBe(false);
});
