// Talking to the catdrop process that served this page.
//
// Every request carries the secret catdrop made for this run. It arrives in
// the address's fragment, which browsers never send anywhere, and is moved to
// this tab's session storage at once so that it leaves the address bar, and
// so that a reload still has it.

const KEY = 'catdrop.token';
let token = null;

export function takeToken() {
  const m = /(?:^#|&)k=([A-Za-z0-9_-]{20,})/.exec(location.hash);
  if (m) {
    try { sessionStorage.setItem(KEY, m[1]); } catch { /* private mode: keep it in memory */ }
    token = m[1];
    history.replaceState(null, '', location.pathname);
    return token;
  }
  try { token = sessionStorage.getItem(KEY); } catch { token = null; }
  return token;
}

export class ApiError extends Error {
  constructor(status, message, field) {
    super(message);
    this.status = status;
    this.field = field || '';
  }
}

export async function api(method, path, body) {
  const init = { method, headers: { 'X-Catdrop-Token': token || '' }, cache: 'no-store', credentials: 'omit', referrerPolicy: 'no-referrer' };
  if (body !== undefined) {
    init.headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(path, init);
  } catch {
    throw new ApiError(0, 'catdrop is not answering. Check that it is still running.');
  }
  let data = {};
  try { data = await res.json(); } catch { /* no body */ }
  if (!res.ok) throw new ApiError(res.status, data.error || `catdrop answered with an error (${res.status}).`, data.field);
  return data;
}

export const get = (path) => api('GET', path);
export const post = (path, body = {}) => api('POST', path, body);

// stream keeps the event stream open, reconnecting when it drops. Every
// connection starts with a snapshot of everything, so a reconnect needs no
// bookkeeping. onStatus hears 'live', 'lost', 'gone' (catdrop quit) and
// 'unauthorized'.
export function stream(onEvent, onStatus) {
  let stopped = false;
  let failures = 0;

  async function once() {
    const ctl = new AbortController();
    let watchdog;
    const arm = () => {
      clearTimeout(watchdog);
      // The server says something at least every 15 seconds.
      watchdog = setTimeout(() => ctl.abort(), 40000);
    };
    arm();
    try {
      const res = await fetch('/api/events', { headers: { 'X-Catdrop-Token': token || '' }, cache: 'no-store', credentials: 'omit', signal: ctl.signal });
      if (res.status === 401 || res.status === 403) return 'unauthorized';
      if (!res.ok || !res.body) return 'lost';
      failures = 0;
      onStatus('live');
      const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
      let buf = '';
      for (;;) {
        const { value, done } = await reader.read();
        if (done) return 'lost';
        arm();
        buf += value;
        let i;
        while ((i = buf.indexOf('\n\n')) >= 0) {
          const block = buf.slice(0, i);
          buf = buf.slice(i + 2);
          let event = 'message';
          let data = '';
          for (const line of block.split('\n')) {
            if (line.startsWith('event: ')) event = line.slice(7);
            else if (line.startsWith('data: ')) data += line.slice(6);
          }
          if (!data) continue;
          if (event === 'shutdown') return 'gone';
          onEvent(event, JSON.parse(data));
        }
      }
    } catch {
      return 'lost';
    } finally {
      clearTimeout(watchdog);
    }
  }

  (async () => {
    while (!stopped) {
      const why = await once();
      if (why === 'unauthorized' || why === 'gone') {
        onStatus(why);
        return;
      }
      failures++;
      // After half a minute of trying, catdrop has most likely quit.
      onStatus(failures > 8 ? 'gone' : 'lost');
      if (failures > 8) return;
      await new Promise((r) => setTimeout(r, Math.min(1000 * failures, 5000)));
    }
  })();

  return () => { stopped = true; };
}
