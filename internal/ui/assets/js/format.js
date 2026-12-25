// Numbers and times, the way a person reads them.

const units = ['kB', 'MB', 'GB', 'TB', 'PB', 'EB'];

// bytes writes a size as every catdrop client does: in thousands, to one
// decimal below a hundred. testdata/size-vectors.json holds them to it.
export function bytes(n) {
  n = Number(n) || 0;
  if (n < 1000) return n === 1 ? '1 byte' : `${n} bytes`;
  let div = 1000;
  let u = 0;
  // The unit is chosen after rounding, so that 999,950 bytes is 1 MB and
  // never 1000 kB.
  while (u < units.length - 1 && Math.floor((n + div / 2) / div) >= 1000) {
    div *= 1000;
    u++;
  }
  const tenths = Math.floor((n + div / 20) / (div / 10));
  return `${tenths >= 1000 ? Math.floor((n + div / 2) / div) : tenths / 10} ${units[u]}`;
}

export function rate(bytesPerSecond) {
  return `${bytes(Math.round(bytesPerSecond))}/s`;
}

export function plural(n, one, many) {
  return `${n} ${n === 1 ? one : many}`;
}

export const files = (n) => plural(n, 'file', 'files');

// timeLeft says roughly how long is left, in words.
export function timeLeft(secs) {
  if (!Number.isFinite(secs) || secs < 0) return '';
  if (secs < 5) return 'a few seconds left';
  if (secs < 60) return `about ${Math.round(secs / 5) * 5} seconds left`;
  const m = Math.round(secs / 60);
  if (m < 60) return `about ${plural(m, 'minute', 'minutes')} left`;
  const hrs = Math.floor(m / 60);
  const rem = m % 60;
  return `about ${plural(hrs, 'hour', 'hours')}${rem ? ` ${plural(rem, 'minute', 'minutes')}` : ''} left`;
}

// countdown is the ticket's clock: m:ss, h:mm:ss, or days.
export function countdown(secs) {
  secs = Math.max(0, Math.floor(secs));
  const d = Math.floor(secs / 86400);
  if (d >= 2) return `${d} days`;
  const hh = Math.floor(secs / 3600);
  const mm = Math.floor((secs % 3600) / 60);
  const ss = secs % 60;
  const p = (n) => String(n).padStart(2, '0');
  return hh > 0 ? `${hh}:${p(mm)}:${p(ss)}` : `${mm}:${p(ss)}`;
}

// spoken is a duration for a screen reader or a sentence.
export function spoken(secs) {
  secs = Math.max(0, Math.round(secs));
  if (secs < 60) return plural(secs, 'second', 'seconds');
  const m = Math.round(secs / 60);
  if (m < 60) return plural(m, 'minute', 'minutes');
  const h = Math.floor(m / 60);
  const rem = m % 60;
  return plural(h, 'hour', 'hours') + (rem ? ` ${plural(rem, 'minute', 'minutes')}` : '');
}

export function clock(unixSeconds) {
  return new Date(unixSeconds * 1000).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
}

let home = '';
export function setHome(h) { home = h || ''; }

// underHome is a path in the home folder, for examples in empty fields.
export function underHome(...parts) {
  const sep = home.includes('\\') ? '\\' : '/';
  return [home || (sep === '/' ? '/home/you' : 'C:\\Users\\you'), ...parts].join(sep);
}

// tilde shortens a path under the home folder.
export function tilde(p) {
  if (!p) return '';
  if (home && (p === home || p.startsWith(home + '/') || p.startsWith(home + '\\'))) return '~' + p.slice(home.length);
  return p;
}

// folderName is what to call a folder: its own name, except for the home
// folder, whose name is the person's and says nothing.
export function folderName(p) {
  return p && p === home ? 'Home folder' : base(p);
}

// shortPath shortens a path under the home folder, and leaves the home folder
// itself in full: a lone ~ says little.
export function shortPath(p) {
  return p === home ? p : tilde(p);
}

// base is the last part of a path.
export function base(p) {
  if (!p) return '';
  const parts = p.split(/[\\/]+/).filter(Boolean);
  return parts.length ? parts[parts.length - 1] : p;
}

// list joins names the way a sentence would: "a, b and c".
export function list(items) {
  if (items.length <= 1) return items.join('');
  return `${items.slice(0, -1).join(', ')} and ${items[items.length - 1]}`;
}

// Speed keeps a few seconds of progress samples to say how fast something
// moves, and so how long it has left.
export class Speed {
  constructor() { this.samples = []; }

  add(done) {
    const now = performance.now();
    const last = this.samples[this.samples.length - 1];
    if (last && done < last[1]) this.samples = []; // started over
    this.samples.push([now, done]);
    while (this.samples.length > 2 && now - this.samples[0][0] > 5000) this.samples.shift();
  }

  // reset forgets the past, so that a pause does not count as slowness.
  reset() { this.samples = []; }

  // bytesPerSecond is 0 until there are enough samples to say.
  get bytesPerSecond() {
    if (this.samples.length < 2) return 0;
    const [t0, b0] = this.samples[0];
    const [t1, b1] = this.samples[this.samples.length - 1];
    if (t1 - t0 < 800) return 0;
    return ((b1 - b0) * 1000) / (t1 - t0);
  }

  secondsLeft(total, done) {
    const bps = this.bytesPerSecond;
    if (!bps || total <= done) return NaN;
    return (total - done) / bps;
  }
}
