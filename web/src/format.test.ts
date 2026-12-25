import { describe, expect, test } from "bun:test";
import vectors from "../../testdata/size-vectors.json";
import { Speed, bytes, percent, spoken, timeLeft } from "./format.ts";
// The desktop window's formatter is plain JavaScript with no test runner of
// its own, so it is held to the same vectors here.
// @ts-expect-error it has no types
import { bytes as windowBytes } from "../../internal/ui/assets/js/format.js";

describe("bytes", () => {
  test("matches the vectors every client is checked against", () => {
    const cases = vectors.sizes;
    expect(cases.length).toBeGreaterThan(10);
    for (const v of cases) {
      // Past 2^53 a JavaScript number is not the integer the vector means.
      if (!Number.isSafeInteger(v.bytes)) continue;
      expect(bytes(v.bytes)).toBe(v.text);
      expect(windowBytes(v.bytes)).toBe(v.text);
    }
  });
});

test("times read as a person would say them", () => {
  expect(timeLeft(2)).toBe("a few seconds left");
  expect(timeLeft(33)).toBe("about 35 seconds left");
  expect(timeLeft(58)).toBe("about 1 minute left");
  expect(timeLeft(61)).toBe("about 1 minute left");
  expect(timeLeft(3 * 3600 + 25 * 60)).toBe("about 3 hours 25 minutes left");
  expect(timeLeft(Number.NaN)).toBe("");
  expect(timeLeft(Number.POSITIVE_INFINITY)).toBe("");
  expect(spoken(0.2)).toBe("1 second");
  expect(spoken(59.7)).toBe("1 minute");
});

test("percent reaches 100 only at the end", () => {
  expect(percent(0, 10)).toBe(0);
  expect(percent(9_999, 10_000)).toBe(99);
  expect(percent(10, 10)).toBe(100);
  expect(percent(0, 0)).toBe(100);
});

test("speed covers the recent past only, and starts again when told", () => {
  const s = new Speed();
  s.add(0, 0);
  s.add(100, 500);
  expect(s.perSecond).toBe(0); // too soon to say
  s.add(1000, 1000);
  expect(s.perSecond).toBe(1000);
  for (let t = 2000; t <= 20_000; t += 1000) s.add(1000 + (t - 1000) * 5, t);
  expect(Math.round(s.perSecond)).toBe(5000);
  s.reset();
  expect(s.perSecond).toBe(0);
});
