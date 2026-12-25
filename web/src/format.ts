/** Numbers and times, the way a person reads them. */

const UNITS = ["kB", "MB", "GB", "TB", "PB", "EB"];

/**
 * bytes writes a size as every catdrop client does: in thousands, to one
 * decimal below a hundred. testdata/size-vectors.json holds them to it.
 */
export function bytes(n: number): string {
  if (n < 1000) return n === 1 ? "1 byte" : `${n} bytes`;
  let div = 1000;
  let u = 0;
  // The unit is chosen after rounding, so that 999,950 bytes is 1 MB and
  // never 1000 kB.
  while (u < UNITS.length - 1 && Math.floor((n + div / 2) / div) >= 1000) {
    div *= 1000;
    u++;
  }
  const tenths = Math.floor((n + div / 20) / (div / 10));
  return `${tenths >= 1000 ? Math.floor((n + div / 2) / div) : tenths / 10} ${UNITS[u]}`;
}

export function plural(n: number, one: string, many: string): string {
  return `${n.toLocaleString("en")} ${n === 1 ? one : many}`;
}

export const files = (n: number) => plural(n, "file", "files");

/** timeLeft says roughly how long is left, in words. */
export function timeLeft(secs: number): string {
  if (!Number.isFinite(secs) || secs < 0) return "";
  if (secs < 5) return "a few seconds left";
  if (secs < 57.5) return `about ${Math.round(secs / 5) * 5} seconds left`;
  return `about ${spoken(Math.max(60, secs))} left`;
}

/** spoken is a length of time as a sentence has it. */
export function spoken(secs: number): string {
  if (secs < 59.5) return plural(Math.max(1, Math.round(secs)), "second", "seconds");
  const m = Math.round(secs / 60);
  if (m < 60) return plural(m, "minute", "minutes");
  const h = Math.floor(m / 60);
  const rem = m % 60;
  return plural(h, "hour", "hours") + (rem ? ` ${plural(rem, "minute", "minutes")}` : "");
}

/**
 * percent is how far along something is, in whole numbers. It reaches 100
 * only when there is nothing left: 99.9% of a large file is still a wait.
 */
export function percent(done: number, total: number): number {
  if (total <= 0 || done >= total) return 100;
  return Math.floor((done / total) * 100);
}

/** WINDOW_MS is how much of the recent past a speed is taken over. */
const WINDOW_MS = 5000;

/**
 * Speed keeps a few seconds of samples to say how fast something moves, and
 * so how long it has left.
 */
export class Speed {
  private samples: { at: number; done: number }[] = [];

  add(done: number, now = performance.now()): void {
    const last = this.samples.at(-1);
    if (last && done < last.done) this.samples = []; // started over
    this.samples.push({ at: now, done });
    while (this.samples.length > 2 && now - this.samples[0].at > WINDOW_MS) this.samples.shift();
  }

  /** reset forgets the past, so that a pause does not count as slowness. */
  reset(): void {
    this.samples = [];
  }

  /** perSecond is 0 until there are enough samples to say. */
  get perSecond(): number {
    const first = this.samples[0];
    const last = this.samples.at(-1);
    if (!first || !last || last.at - first.at < 800) return 0;
    return ((last.done - first.done) * 1000) / (last.at - first.at);
  }
}
