// The transfers on the board: an invitation being shared is drawn as a claim
// ticket, the thing you hand over; a download or an upload as a plain record
// of its progress.
//
// Everything shown here that the other side chose (file names, the sender's
// description, error text) goes in as text only.

import { h, svg, text, attr, toggle, replace, keyed, progressBar } from './dom.js';
import { get, post } from './api.js';
import * as fmt from './format.js';
import { PathPicker } from './pickers.js';

let uid = 0;
const nextId = (p) => `${p}-${++uid}`;

export class TransferList {
  constructor(app) {
    this.app = app;
    this.items = new Map();
    this.list = h('div', { class: 'board-list' });
    // Where the first ticket will be, before there is one.
    this.empty = h('div', { class: 'ghost' },
      h('div', { class: 'ghost-main' },
        h('p', { class: 'ghost-title', text: 'Your invitations appear here' }),
        h('p', { text: 'Create one and give it to someone. It works for as long as you see it here and catdrop is running, and what you send is kept nowhere in between.' })),
      h('div', { class: 'ghost-stub', 'aria-hidden': 'true' }, h('span', { class: 'slot' })));
    this.el = h('section', { class: 'board', 'aria-labelledby': 'board-h' },
      h('h2', { id: 'board-h', class: 'visually-hidden', text: 'Transfers' }),
      this.empty, this.list);
    this.timer = setInterval(() => this.tick(), 1000);
  }

  // reset shows exactly these transfers, newest first.
  reset(list) {
    const keep = new Set(list.map((t) => t.id));
    for (const id of [...this.items.keys()]) if (!keep.has(id)) this.remove(id);
    for (const t of list) this.set(t);
  }

  set(t) {
    let item = this.items.get(t.id);
    if (item && item.kind !== kindOf(t)) {
      // A download that found an inbox becomes an upload: same place, new face.
      const old = item;
      item = makeItem(t, this.app);
      old.el.replaceWith(item.el);
      this.items.set(t.id, item);
    }
    if (!item) {
      item = makeItem(t, this.app);
      this.items.set(t.id, item);
      const after = [...this.items.values()].filter((i) => i !== item && i.created > t.created).sort((a, b) => a.created - b.created).pop();
      if (after) after.el.after(item.el);
      else this.list.prepend(item.el);
    }
    item.update(t);
    this.changed();
  }

  changed() {
    this.empty.hidden = this.items.size > 0;
    this.app.desk?.classList.toggle('has-items', this.items.size > 0);
  }

  remove(id) {
    const item = this.items.get(id);
    if (!item) return;
    const hadFocus = item.el.contains(document.activeElement);
    const next = item.el.nextElementSibling || item.el.previousElementSibling;
    item.el.remove();
    this.items.delete(id);
    this.changed();
    if (hadFocus) (next || this.app.homeFocus()).focus();
  }

  focus(id) {
    const item = this.items.get(id);
    if (!item) return false;
    item.el.focus({ preventScroll: true });
    item.el.scrollIntoView({ block: 'nearest', behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' });
    return true;
  }

  tick() {
    for (const item of this.items.values()) item.tick?.();
  }
}

const kindOf = (t) => (t.kind === 'send' || t.kind === 'inbox' ? 'ticket' : t.kind === 'put' ? 'put' : 'get');

function makeItem(t, app) {
  switch (kindOf(t)) {
    case 'ticket': return new TicketItem(t, app);
    default: return new FetchItem(t, app, kindOf(t));
  }
}

// Notes are what the child said along the way: warnings in plain view,
// everything else, and the route, behind Details.
class Notes {
  constructor() {
    this.warnings = h('ul', { class: 'warnings' });
    this.net = h('dl', { class: 'netinfo' });
    this.logs = h('ol', { class: 'logs' });
    this.details = h('details', { class: 'details' }, h('summary', { text: 'Details' }), this.net, this.logs);
    this.el = h('div', { class: 'notes' }, this.warnings, this.details);
    this.seen = -1;
  }

  update(t) {
    const logs = t.logs || [];
    const sig = `${logs.length}:${logs.length ? logs[logs.length - 1].at : 0}:${JSON.stringify(t.network || {})}`;
    if (sig === this.seen) return;
    this.seen = sig;
    const warns = logs.filter((l) => l.level === 'warn');
    replace(this.warnings, warns.map((l) => h('li', { class: 'warning' }, h('span', { class: 'warning-mark', 'aria-hidden': 'true', text: '!' }), h('span', { text: sentence(l.message) }))));
    const n = t.network;
    const rows = [];
    if (n) {
      if (n.node) rows.push(['Public node', n.node]);
      if (n.relay?.length) rows.push(['Relay', n.relay.join(', ')]);
      rows.push(['Private', n.private ? 'Yes: the other side is not told your IP address' : 'No']);
      if (n.hops?.length) rows.push(['Hops', n.hops.join(', ')]);
      if (n.via) rows.push(['Proxy', n.via]);
      if (n.broker) rows.push(['Short links from', n.broker]);
    }
    replace(this.net, rows.map(([k, v]) => [h('dt', { text: k }), h('dd', { text: v })]));
    replace(this.logs, logs.map((l) => h('li', { class: l.level === 'warn' ? 'log is-warn' : 'log' },
      h('time', { text: new Date(l.at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }) }),
      h('span', { text: sentence(l.message) }))));
    this.details.hidden = !rows.length && !logs.length;
  }
}

// sentence capitalises a message from the engine, which writes for a
// terminal in lower case, and ends it with a full stop.
function sentence(s) {
  s = String(s || '').trim();
  if (!s) return s;
  s = s[0].toUpperCase() + s.slice(1);
  return /[.!?)]$/.test(s) ? s : `${s}.`;
}

function btn(label, onclick, cls = 'btn') {
  return h('button', { type: 'button', class: cls, text: label, onclick });
}

// act runs a request from a button, showing a failure beside it.
async function act(button, errEl, fn) {
  if (button) button.disabled = true;
  if (errEl) text(errEl, '');
  try {
    await fn();
  } catch (e) {
    if (errEl) text(errEl, e.message);
  } finally {
    if (button) button.disabled = false;
  }
}

// ---------------------------------------------------------------- tickets

class TicketItem {
  constructor(t, app) {
    this.app = app;
    this.kind = 'ticket';
    this.created = t.created;
    this.id = t.id;
    const titleId = nextId('tt');

    this.kindLine = h('p', { class: 'ticket-kind' });
    this.title = h('h3', { class: 'ticket-title', id: titleId });
    this.body = keyed(h('div', { class: 'ticket-body' }));
    this.actions = keyed(h('div', { class: 'ticket-actions' }));
    this.actionErr = h('p', { class: 'inline-error', role: 'alert' });

    this.admits = h('p', { class: 'stub-admits' });
    this.slots = h('div', { class: 'slots', 'aria-hidden': 'true' });
    this.clock = h('p', { class: 'stub-clock', 'aria-hidden': 'true' });
    this.clockLabel = h('p', { class: 'stub-label', 'aria-hidden': 'true' });
    this.clockSr = h('p', { class: 'visually-hidden' });

    this.ticket = h('div', { class: 'ticket' },
      h('div', { class: 'ticket-main' }, this.kindLine, this.title, this.body.el, this.actions.el, this.actionErr),
      h('div', { class: 'ticket-stub' }, this.admits, this.slots, h('div', { class: 'stub-time' }, this.clock, this.clockLabel), this.clockSr));

    this.status = h('p', { class: 'item-status' });
    this.people = h('ul', { class: 'people', 'aria-label': 'Recipients' });
    this.arrivals = keyed(h('div', { class: 'arrivals' }));
    this.notes = new Notes();
    this.below = h('div', { class: 'item-below' }, this.status, this.people, this.arrivals.el, this.notes.el);
    this.el = h('article', { class: 'item item-ticket', tabindex: '-1', 'aria-labelledby': titleId }, this.ticket, this.below);
    this.said = '';
  }

  update(t) {
    this.t = t;
    const inbox = t.kind === 'inbox';
    const ended = t.phase === 'ended';
    toggle(this.ticket, 'is-void', ended);
    toggle(this.ticket, 'is-pending', !t.invitation && !ended);
    toggle(this.el, 'is-ended', ended);

    text(this.kindLine, inbox ? 'Inbox invitation' : 'Invitation');
    text(this.title, inbox ? `Files go to ${fmt.folderName(t.dir)}` : offerTitle(t));

    // The middle of the ticket: what is being prepared, then the invitation.
    if (!t.invitation) {
      this.body.show(ended ? 'none' : 'prep', (el) => {
        const line = h('p', { class: 'prep-line' });
        const bar = progressBar('Preparing the files');
        el.append(line, bar.el);
        return (t) => {
          if (t.hashing) {
            text(line, `Preparing ${t.hashing.file}`);
            bar.set(t.hashing.total ? t.hashing.done / t.hashing.total : 0);
            bar.el.hidden = false;
          } else {
            text(line, ended ? '' : t.phase === 'starting' ? 'Starting…' : 'Connecting to the relay…');
            bar.el.hidden = true;
          }
        };
      }, t);
    } else {
      this.body.show('code', (el) => this.buildCode(el), t);
    }

    this.actions.show(ended ? 'ended' : t.invitation ? 'live' : 'prep', (el) => this.buildActions(el, ended, !!t.invitation), t);

    this.updateStub(t);
    this.updatePeople(t);
    if (inbox) this.updateArrivals(t);
    text(this.status, this.statusLine(t));
    this.notes.update(t);
    this.announce(t);
  }

  buildCode(el) {
    const code = h('code', { class: 'ticket-code', tabindex: '0', 'aria-label': 'The invitation' });
    const more = h('button', { type: 'button', class: 'link-btn ticket-more', 'aria-expanded': 'false', text: 'Show all of it' });
    more.addEventListener('click', () => {
      const open = code.classList.toggle('is-open');
      attr(more, 'aria-expanded', open ? 'true' : 'false');
      text(more, open ? 'Show less' : 'Show all of it');
    });
    code.addEventListener('focus', () => {
      const r = document.createRange();
      r.selectNodeContents(code);
      const sel = getSelection();
      sel.removeAllRanges();
      sel.addRange(r);
    });
    el.append(h('div', { class: 'code-wrap' }, code), more);
    return (t) => {
      text(code, t.invitation);
      more.hidden = t.invitation.length < 140;
    };
  }

  buildActions(el, ended, live) {
    if (ended) {
      el.append(btn('Dismiss', (e) => act(e.currentTarget, this.actionErr, () => post(`/api/transfers/${this.id}/dismiss`)), 'btn btn-on-ticket-quiet'));
      return null;
    }
    const stop = btn('Stop sharing', () => this.confirmStop(el, stop), 'btn btn-on-ticket-quiet');
    if (!live) {
      text(stop, 'Cancel');
      el.append(stop);
      return (t) => { stop.disabled = !!t.stopping; };
    }
    const copy = btn('Copy invitation', () => this.copy(copy), 'btn btn-on-ticket');
    copy.dataset.autofocus = '';
    // Only a link can be opened by a phone's camera.
    const phone = /^https?:/.test(this.t.invitation) ? this.phoneCode() : null;
    el.append(...[copy, phone?.button, stop, phone?.panel].filter(Boolean));
    return (t) => {
      stop.disabled = !!t.stopping;
      text(stop, t.stopping ? 'Stopping…' : 'Stop sharing');
    };
  }

  // phoneCode is the link as a QR code, drawn when first asked for.
  phoneCode() {
    const panel = h('div', { class: 'qr', hidden: true });
    const button = btn('Show QR code', () => act(button, this.actionErr, async () => {
      if (panel.hidden && !panel.children.length) {
        const { rows, quiet } = await get(`/api/transfers/${this.id}/qr`);
        const size = rows.length + 2 * quiet;
        // One path of unit squares, so that no seams show between them.
        let d = '';
        rows.forEach((row, y) => {
          for (const m of row.matchAll(/1+/g)) d += `M${m.index + quiet} ${y + quiet}h${m[0].length}v1h-${m[0].length}z`;
        });
        panel.append(
          svg('svg', { class: 'qr-code', viewBox: `0 0 ${size} ${size}`, 'shape-rendering': 'crispEdges', role: 'img', 'aria-label': 'QR code of the invitation link' },
            svg('rect', { width: size, height: size, fill: '#fff' }), svg('path', { d, fill: '#000' })),
          h('p', { class: 'qr-note', text: 'Point a phone’s camera at it to open the link there. Whoever scans it holds the invitation.' }));
      }
      panel.hidden = !panel.hidden;
      attr(button, 'aria-expanded', panel.hidden ? 'false' : 'true');
      text(button, panel.hidden ? 'Show QR code' : 'Hide QR code');
    }), 'btn btn-on-ticket-quiet');
    attr(button, 'aria-expanded', 'false');
    return { button, panel };
  }

  // confirmStop asks first when someone is part-way through receiving, since
  // a stopped invitation cannot be brought back.
  confirmStop(el, stop) {
    const busy = (this.t.peers || []).filter((p) => p.state === 'connected' && !p.finished);
    const doStop = () => act(stop, this.actionErr, () => post(`/api/transfers/${this.id}/stop`));
    if (!busy.length) {
      doStop();
      return;
    }
    const who = busy.length === 1 ? `Person ${busy[0].n} is` : `${busy.length} people are`;
    const box = h('div', { class: 'confirm', role: 'group', 'aria-label': 'Confirm stop' },
      h('p', { text: `${who} still receiving. Stopping cuts them off, and the invitation stops working for good.` }));
    const others = [...el.children].filter((c) => !c.hidden);
    const back = () => { box.remove(); for (const c of others) c.hidden = false; };
    const yes = btn('Stop sharing', () => { back(); doStop(); }, 'btn btn-on-ticket');
    const no = btn('Keep sharing', () => { back(); stop.focus(); }, 'btn btn-on-ticket-quiet');
    box.append(h('div', { class: 'btn-row' }, yes, no));
    for (const c of others) c.hidden = true;
    el.append(box);
    no.focus();
  }

  async copy(button) {
    const inv = this.t.invitation;
    let ok = false;
    try {
      await navigator.clipboard.writeText(inv);
      ok = true;
    } catch {
      try {
        await post(`/api/transfers/${this.id}/copy`);
        ok = true;
      } catch (e) {
        text(this.actionErr, e.message);
      }
    }
    if (!ok) return;
    text(button, 'Copied');
    toggle(button, 'is-done', true);
    this.app.announce('Invitation copied.');
    clearTimeout(this.copyTimer);
    this.copyTimer = setTimeout(() => {
      text(button, 'Copy invitation');
      toggle(button, 'is-done', false);
    }, 2000);
  }

  updateStub(t) {
    const admits = t.anyone ? 'anyone' : (t.admits || t.recipients || 1);
    text(this.admits, admits === 'anyone' ? 'Admits anyone' : admits === 1 ? 'Admits one' : `Admits ${admits}`);

    const peers = t.peers || [];
    const slots = [];
    if (admits === 'anyone') {
      for (const p of peers.slice(-12)) slots.push(p);
    } else {
      for (let i = 1; i <= Math.min(admits, 24); i++) slots.push(peers.find((p) => p.n === i) || null);
    }
    while (this.slots.children.length > slots.length) this.slots.lastChild.remove();
    while (this.slots.children.length < slots.length) this.slots.append(h('span', { class: 'slot' }));
    slots.forEach((p, i) => {
      const s = this.slots.children[i];
      const state = !p ? 'open' : p.finished ? 'done' : p.state === 'gone' ? 'gone' : 'busy';
      if (s.dataset.state !== state) s.dataset.state = state;
      s.style.setProperty('--p', String(p && p.total ? Math.min(1, p.done / p.total) : 0));
    });
    if (admits === 'anyone') {
      const n = peers.filter((p) => p.finished).length;
      attr(this.slots, 'data-count', peers.length ? `${n} done` : '');
    }
    this.tick();
  }

  tick() {
    const t = this.t;
    if (!t) return;
    if (t.phase === 'ended') {
      text(this.clock, 'Ended');
      text(this.clockLabel, t.end?.at ? `at ${new Date(t.end.at).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' })}` : '');
      text(this.clockSr, 'This invitation no longer works.');
      toggle(this.clock, 'is-word', true);
      toggle(this.ticket, 'is-ending', false);
      return;
    }
    toggle(this.clock, 'is-word', false);
    if (!t.expires_at) {
      text(this.clock, fmt.countdown(t.expire_secs || 1800));
      text(this.clockLabel, 'once it starts');
      text(this.clockSr, '');
      return;
    }
    const left = t.expires_at - Date.now() / 1000;
    text(this.clock, fmt.countdown(left));
    text(this.clockLabel, 'left');
    text(this.clockSr, `Works until ${fmt.clock(t.expires_at)}, or until you stop it.`);
    toggle(this.ticket, 'is-ending', left < 60);
  }

  updatePeople(t) {
    const peers = t.kind === 'send' ? (t.peers || []) : [];
    while (this.people.children.length > peers.length) this.people.lastChild.remove();
    peers.forEach((p, i) => {
      let row = this.people.children[i];
      if (!row) {
        const bar = progressBar(`Person ${p.n}`);
        row = h('li', { class: 'person' },
          h('span', { class: 'person-name', text: `Person ${p.n}` }),
          h('span', { class: 'person-state' }),
          bar.el);
        row.bar = bar;
        this.people.append(row);
      }
      const frac = p.total ? p.done / p.total : 0;
      let state;
      if (p.finished) state = 'Has everything';
      else if (p.state === 'gone') state = `Left at ${Math.floor(frac * 100)}%`;
      else if (!p.total) state = 'Connected';
      else state = `Receiving, ${Math.floor(frac * 100)}%`;
      text(row.children[1], state);
      row.bar.set(p.finished ? 1 : frac, state);
      row.bar.el.hidden = p.finished || p.state === 'gone' || !p.total;
      toggle(row, 'is-done', p.finished);
    });
    this.people.hidden = !peers.length;
  }

  updateArrivals(t) {
    const recv = t.received || [];
    const busy = (t.peers || []).filter((p) => p.state === 'connected' && p.file && p.done < p.total);
    this.arrivals.show(`${t.received_count}:${busy.length}:${t.phase}`, (el) => {
      if (!recv.length && !busy.length) return null;
      const list = h('ul', { class: 'filelist', 'aria-label': 'Files received' });
      recv.slice().reverse().forEach((r) => {
        const idx = recv.indexOf(r);
        list.append(h('li', { class: 'file is-done' },
          h('span', { class: 'file-name', text: r.file }),
          h('span', { class: 'file-size', text: fmt.bytes(r.size) }),
          btn('Show', () => post(`/api/transfers/${this.id}/reveal`, { index: idx }).catch((e) => text(this.actionErr, e.message)), 'link-btn')));
      });
      const now = h('div', { class: 'incoming' });
      el.append(now, list);
      const bars = new Map();
      return (t) => {
        const busy = (t.peers || []).filter((p) => p.state === 'connected' && p.file && p.done < p.total);
        for (const p of busy) {
          let b = bars.get(p.id);
          if (!b) {
            const line = h('p', { class: 'incoming-line' });
            const bar = progressBar('Receiving');
            now.append(line, bar.el);
            b = { line, bar };
            bars.set(p.id, b);
          }
          text(b.line, `Receiving ${p.file}`);
          b.bar.set(p.total ? p.done / p.total : 0);
        }
      };
    }, t);
  }

  statusLine(t) {
    const inbox = t.kind === 'inbox';
    const admits = t.anyone ? 0 : (t.admits || t.recipients || 1);
    const peers = t.peers || [];
    const done = peers.filter((p) => p.finished).length;
    const busy = peers.filter((p) => p.state === 'connected' && !p.finished);
    if (t.stopping) return 'Stopping. The invitation stops working as soon as this finishes.';
    switch (t.phase) {
      case 'starting': return 'Starting…';
      case 'preparing': return inbox ? 'Connecting to the relay…' : 'Preparing your files. Large files take a moment.';
      case 'sharing':
        if (inbox) {
          if (busy.length) return 'Someone is sending you files.';
          if (t.received_count) return `${fmt.files(t.received_count)} received so far.`;
          return admits === 1 ? 'Waiting for files. Give the invitation to the person who will send them.'
            : admits === 0 ? 'Waiting for files. Anyone you give the invitation to can send you some.'
              : `Waiting for files. The first ${admits} people to open the invitation can send you some.`;
        }
        if (!peers.length) {
          return admits === 1 ? 'Waiting for the person to open it. Copy the invitation and give it to them.'
            : admits === 0 ? 'Waiting for people to open it. Anyone you give it to can.'
              : `Waiting for people to open it. The first ${admits} to do so are the only ones it serves.`;
        }
        if (admits === 1) {
          if (done) return 'They have everything.';
          if (!busy.length) return 'They left before it finished. The invitation still works for them, and picks up where they stopped.';
          return busy[0].total ? 'Sending now. Keep catdrop open until it finishes.' : 'They have opened it, and are looking at what you sent.';
        }
        if (admits === 0) return `${plural(done, 'person has', 'people have')} everything. Still open to anyone with the invitation.`;
        return `${done} of ${admits} have everything.`;
      case 'ended': return this.endLine(t);
    }
    return '';
  }

  endLine(t) {
    const e = t.end || {};
    const inbox = t.kind === 'inbox';
    switch (e.reason) {
      case 'complete':
        return inbox ? `Done. What they sent is in ${fmt.tilde(t.dir)}, and the invitation no longer works.`
          : 'Done. Everyone it was for has the files, and the invitation no longer works.';
      case 'expired':
        return `Expired at ${new Date(e.at).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' })}. The invitation no longer works.`;
      case 'interrupted':
        return 'You stopped sharing. The invitation no longer works.';
    }
    if (e.problem === 'setup') return 'catdrop has no relay to meet the other person through. Set one up in Settings, then try again.';
    if (e.problem === 'relay') return `${sentence(e.message)} Check the relay in Settings, or try again in a while.`;
    return `Could not share: ${sentence(e.message || 'catdrop stopped without saying why')}`;
  }

  announce(t) {
    const peers = t.peers || [];
    const key = `${t.phase}:${t.invitation ? 1 : 0}:${peers.map((p) => `${p.n}${p.state}${p.finished ? 1 : 0}`).join(',')}:${t.received_count || 0}`;
    if (key === this.said) return;
    const before = this.said;
    this.said = key;
    if (!before) return;
    if (t.phase === 'sharing' && !before.startsWith('sharing:1')) {
      this.app.announce('Invitation ready. Copy it and give it to the person it is for.');
    } else if (t.phase === 'ended') {
      this.app.announce(this.endLine(t));
    } else {
      const last = peers[peers.length - 1];
      if (last) this.app.announce(last.finished ? `Person ${last.n} has everything.` : last.state === 'gone' ? `Person ${last.n} left.` : `Person ${last.n} connected.`);
    }
  }
}

function plural(n, one, many) { return `${n} ${n === 1 ? one : many}`; }

function offerTitle(t) {
  if (t.offer_count) return `${fmt.files(t.offer_count)}, ${fmt.bytes(t.total_size)}`;
  const names = (t.paths || []).map(fmt.base);
  if (names.length <= 2) return fmt.list(names);
  return `${names[0]} and ${names.length - 1} more`;
}

// ------------------------------------------------------ downloads, uploads

class FetchItem {
  constructor(t, app, kind) {
    this.app = app;
    this.kind = kind;
    this.created = t.created;
    this.id = t.id;
    this.speed = new fmt.Speed();
    const titleId = nextId('ft');
    this.kindLine = h('p', { class: 'fetch-kind' });
    this.title = h('h3', { class: 'fetch-title', id: titleId });
    this.hint = h('p', { class: 'their-words' });
    this.body = keyed(h('div', { class: 'fetch-body' }));
    this.err = h('p', { class: 'inline-error', role: 'alert' });
    this.notes = new Notes();
    this.el = h('article', { class: `item item-fetch is-${kind}`, tabindex: '-1', 'aria-labelledby': titleId },
      h('header', { class: 'fetch-head' }, this.kindLine, this.title),
      this.hint, this.body.el, this.err, this.notes.el);
    this.said = '';
  }

  update(t) {
    this.t = t;
    const put = t.kind === 'put';
    toggle(this.el, 'is-ended', t.phase === 'ended');
    text(this.kindLine, put ? 'Upload to someone’s inbox' : t.phase === 'dropbox' ? 'Someone’s inbox' : 'Download');
    text(this.title, this.titleText(t));

    // A note that only counts the files says what the title says.
    if (t.hint && t.hint !== this.title.textContent) {
      replace(this.hint, h('span', { class: 'their-words-label', text: 'The sender’s description' }), ' ', h('q', { text: t.hint }));
      this.hint.hidden = false;
    } else {
      this.hint.hidden = true;
    }

    const e = t.end || {};
    const key = t.phase === 'ended' ? `ended:${e.reason}:${e.problem || ''}:${e.message === 'cancelled' ? 'declined' : ''}` : t.phase;
    if (t.held === 'reconnecting') this.speed.reset();
    else if (t.phase === 'receiving' || t.phase === 'uploading') this.speed.add(t.overall_done || 0);
    this.body.show(key, (el) => this.build(el, t), t);
    this.notes.update(t);
    this.announce(t);
  }

  titleText(t) {
    if (t.kind === 'put') {
      const files = t.files || [];
      const size = files.reduce((a, f) => a + (f.size || 0), 0);
      return files.length ? `${fmt.list(files.slice(0, 2).map((f) => f.name))}${files.length > 2 ? ` and ${files.length - 2} more` : ''}, ${fmt.bytes(size)}` : 'Files for their inbox';
    }
    if (t.phase === 'dropbox') return 'Send files to their inbox';
    if (t.offer_count) return `${fmt.files(t.offer_count)}, ${fmt.bytes(t.total_size)}`;
    return t.phase === 'ended' ? 'The invitation did not open' : 'Opening an invitation';
  }

  build(el, t) {
    const id = this.id;
    const stop = (label) => btn(label, (ev) => act(ev.currentTarget, this.err, () => post(`/api/transfers/${id}/stop`)));
    const dismiss = (cls = 'btn btn-quiet') => btn('Dismiss', (ev) => act(ev.currentTarget, this.err, () => post(`/api/transfers/${id}/dismiss`)), cls);
    const retry = (label) => {
      const b = btn(label, (ev) => act(ev.currentTarget, this.err, () => post(`/api/transfers/${id}/retry`)), 'btn btn-primary');
      b.dataset.autofocus = '';
      return b;
    };
    const say = (s, cls = 'item-status') => h('p', { class: cls, text: s });
    const e = t.end || {};

    switch (t.phase) {
      case 'starting':
      case 'opening':
      case 'connecting': {
        const line = say('');
        el.append(line, h('span', { class: 'bar is-busy', 'aria-hidden': 'true' }, h('span', { class: 'bar-fill' })), h('div', { class: 'btn-row' }, stop('Cancel')));
        return (t) => text(line, t.phase === 'connecting' ? (t.kind === 'put' ? 'Connecting to their inbox…' : 'Connecting to the sender…') : t.attempts > 1 ? 'Opening the invitation again…' : 'Opening the invitation…');
      }

      case 'offered': return this.buildOffer(el, t);

      case 'receiving':
      case 'uploading': return this.buildProgress(el, t, stop);

      case 'dropbox': return this.buildDropBox(el, dismiss);
    }

    // Ended.
    const files = fileList(t, { done: e.reason === 'complete' });
    if (e.reason === 'complete') {
      if (t.kind === 'put') {
        el.append(say(`Uploaded ${fmt.files(t.uploaded)}. ${t.uploaded === 1 ? 'It is' : 'They are'} in the other person’s inbox now.`), files.el, h('div', { class: 'btn-row' }, dismiss('btn')));
      } else {
        const show = btn('Show in folder', (ev) => act(ev.currentTarget, this.err, () => post(`/api/transfers/${id}/reveal`, { index: -1 })), 'btn btn-primary');
        show.dataset.autofocus = '';
        el.append(say(`Saved ${fmt.files(t.saved_count)} to ${fmt.tilde(t.dir)}.`), files.el, h('div', { class: 'btn-row' }, show, dismiss()));
      }
      return files.update;
    }
    if (e.reason === 'interrupted' && e.message === 'cancelled') {
      el.append(say('You declined. Nothing was saved.'), h('div', { class: 'btn-row' }, dismiss('btn')));
      return null;
    }
    if (e.reason === 'interrupted') {
      if (t.kind === 'put') {
        el.append(say('Stopped. The other side throws away any file that was cut short; upload again to send the rest.'), h('div', { class: 'btn-row' }, retry('Upload again'), dismiss()));
      } else if (t.dir) {
        el.append(say('Stopped. What arrived is kept, and resuming picks up from there, as long as the sender is still sharing.'), files.el, h('div', { class: 'btn-row' }, retry('Resume download'), dismiss()));
        return (t) => files.update(t);
      } else {
        el.append(say('Stopped before anything was saved.'), h('div', { class: 'btn-row' }, retry('Open it again'), dismiss()));
      }
      return null;
    }
    // Errors.
    let msg;
    let again = 'Try again';
    switch (e.problem) {
      case 'unreachable':
        msg = t.kind === 'put' ? 'Could not reach their inbox. They may have closed it, or it expired.' : 'Could not reach the sender. They may have stopped sharing, or the invitation expired.';
        break;
      case 'lost':
        msg = t.kind === 'put'
          ? 'The connection to their inbox was lost, and it does not answer any more. They may have closed it, or their computer may be asleep or offline.'
          : 'The connection to the sender was lost, and they do not answer any more. They may have stopped sharing, or their computer may be asleep or offline.';
        break;
      case 'invitation':
        msg = 'That invitation could not be opened. Check that you copied all of it, and that it has not been opened already.';
        again = '';
        break;
      case 'offer':
        msg = 'This invitation offers files rather than taking them. Open it from Receive to download them.';
        again = '';
        break;
      case 'relay':
        msg = `${sentence(e.message)} Check the relay in Settings, or try again in a while.`;
        break;
      default:
        msg = `${t.kind === 'put' ? 'The upload' : 'The download'} stopped: ${sentence(e.message || 'catdrop stopped without saying why')}`;
    }
    el.append(say(msg, 'item-status is-error'));
    if (t.dir && t.kind === 'get') {
      el.append(say(e.problem === 'lost'
        ? 'What arrived is kept. Trying again goes on from there if they are still sharing, and so does a new invitation for the same files, saved to the same folder.'
        : 'Anything that arrived is kept, and trying again resumes from there.', 'hint'));
    }
    el.append(h('div', { class: 'btn-row' }, again ? retry(again) : null, dismiss(again ? undefined : 'btn')));
    return null;
  }

  buildOffer(el, t) {
    const files = fileList(t, {});
    const dest = this.app.settings.effective_download_dir || '';
    const destName = fmt.folderName(dest) || 'Downloads';
    const where = h('p', { class: 'save-where' }, 'Saves to ', h('strong', { text: destName }), h('span', { class: 'folder-path', text: ` ${fmt.shortPath(dest)}` }));
    const accept = (dir, b) => act(b, this.err, () => post(`/api/transfers/${this.id}/accept`, { dir }));
    const save = btn(`Save to ${destName}`, (ev) => accept(dest, ev.currentTarget), 'btn btn-primary');
    save.dataset.autofocus = '';
    const typedId = nextId('dest');
    const typed = h('div', { class: 'typed', hidden: true },
      h('label', { class: 'label', for: typedId, text: 'Full path of the folder to save to' }));
    const typedInput = h('input', { id: typedId, class: 'input', type: 'text', spellcheck: 'false', autocomplete: 'off', value: dest });
    const typedGo = btn('Save here', (ev) => accept(typedInput.value, ev.currentTarget));
    typed.append(h('div', { class: 'typed-row' }, typedInput, typedGo));
    const other = btn('Save to folder…', async (ev) => {
      const b = ev.currentTarget;
      if (!this.app.settings.dialogs) {
        typed.hidden = false;
        typedInput.focus();
        return;
      }
      b.disabled = true;
      text(this.err, '');
      try {
        const res = await post('/api/dialog', { purpose: 'save-folder' });
        if (res.unavailable) {
          typed.hidden = false;
          typedInput.focus();
        } else if (res.entries?.length) {
          await post(`/api/transfers/${this.id}/accept`, { dir: res.entries[0].path });
        }
      } catch (e2) {
        text(this.err, e2.message);
      } finally {
        b.disabled = false;
      }
    });
    const decline = btn('Decline', (ev) => act(ev.currentTarget, this.err, () => post(`/api/transfers/${this.id}/stop`)));
    el.append(files.el, where, h('div', { class: 'btn-row' }, save, other, decline), typed);
    return files.update;
  }

  buildProgress(el, t, stop) {
    const put = t.kind === 'put';
    const bar = progressBar(put ? 'Upload' : 'Download');
    const amount = h('span', { class: 'amount' });
    const speed = h('span', { class: 'speed' });
    const left = h('span', { class: 'left' });
    const now = h('p', { class: 'now' });
    const files = fileList(t, {});
    el.append(h('div', { class: 'progress-head' }, amount, speed, left), bar.el, now, files.el, h('div', { class: 'btn-row' }, stop(put ? 'Stop upload' : 'Stop download')));
    return (t) => {
      const total = t.overall_total || t.total_size || 0;
      const done = t.overall_done || 0;
      text(amount, `${fmt.bytes(done)} of ${fmt.bytes(total)}`);
      const bps = t.held ? 0 : this.speed.bytesPerSecond;
      text(speed, bps ? fmt.rate(bps) : '');
      text(left, bps ? fmt.timeLeft(this.speed.secondsLeft(total, done)) : '');
      bar.set(total ? done / total : 0, `${Math.floor(total ? (done / total) * 100 : 0)}%, ${fmt.bytes(done)} of ${fmt.bytes(total)}`);
      const them = put ? 'their inbox' : 'the sender';
      toggle(now, 'is-held', Boolean(t.held) && !t.stopping);
      text(now, t.stopping ? 'Stopping…'
        : t.held === 'reconnecting' ? `The connection dropped. Reaching ${them} again…`
        : t.held ? 'Nothing has come through for a few seconds. Their computer or the connection may be held up.'
        : t.current?.file ? `${put ? 'Uploading' : 'Receiving'} ${t.current.file}` : '');
      files.update(t);
    };
  }

  buildDropBox(el, dismiss) {
    const picker = new PathPicker({ dialogs: this.app.settings.dialogs, filesPurpose: 'upload-files', folderPurpose: 'upload-folder', listLabel: 'Files to upload' });
    const go = btn('Upload', (ev) => {
      if (!picker.paths().length) {
        text(this.err, 'Add the files or folders to send them first.');
        return;
      }
      act(ev.currentTarget, this.err, () => post(`/api/transfers/${this.id}/upload`, { paths: picker.paths() }));
    }, 'btn btn-primary');
    el.append(h('p', { class: 'item-status', text: 'This invitation does not offer files; it takes them. Choose what to send, and it goes straight into their folder.' }),
      picker.el, h('div', { class: 'btn-row' }, go, dismiss()));
    const first = picker.el.querySelector('button:not([hidden])');
    if (first) first.dataset.autofocus = '';
    return null;
  }

  announce(t) {
    const e = t.end || {};
    const key = t.held === 'reconnecting' ? 'reconnecting' : `${t.phase}:${e.reason || ''}`;
    if (key === this.said) return;
    const before = this.said;
    this.said = key;
    if (!before) return;
    const msgs = {
      offered: `The sender is offering ${this.titleText(t)}. Choose where to save it.`,
      receiving: 'Downloading.',
      uploading: 'Uploading.',
      dropbox: 'This invitation is someone’s inbox. Choose files to send them.',
      'ended:complete': t.kind === 'put' ? 'Upload complete.' : 'Download complete.',
      'ended:interrupted': 'Stopped.',
      'ended:error': t.kind === 'put' ? 'The upload failed.' : 'The download failed.',
    };
    const m = key === 'reconnecting' ? 'The connection dropped. Reconnecting.' : msgs[t.phase] || msgs[`${t.phase}:${e.reason}`];
    if (m) this.app.announce(m);
  }
}

// fileList shows a transfer's files, a few at first, with a way to see all,
// and marks those already saved.
function fileList(t, { done }) {
  const list = h('ul', { class: 'filelist', 'aria-label': 'Files' });
  const more = h('button', { type: 'button', class: 'link-btn', hidden: true });
  const el = h('div', { class: 'files' }, list, more);
  let open = false;
  let rows = -1;
  let last;
  more.addEventListener('click', () => {
    open = !open;
    rows = -1;
    update(last);
  });
  const SHOW = 5;
  function update(t) {
    last = t;
    const files = t.files || [];
    const total = files.length + (t.files_more || 0);
    const n = open ? files.length : Math.min(files.length, SHOW);
    if (n !== rows) {
      rows = n;
      replace(list, files.slice(0, n).map((f) => h('li', { class: 'file' },
        h('span', { class: 'file-name', text: f.name }),
        h('span', { class: 'file-size', text: fmt.bytes(f.size) }))));
    }
    // A download goes in list order, so the files before the count are the
    // finished ones.
    // An upload lists what was chosen, folders whole, so only a download
    // can mark its files one by one.
    const finished = done ? total : t.kind === 'put' ? 0 : t.saved_count || 0;
    [...list.children].forEach((li, i) => {
      toggle(li, 'is-done', i < finished);
      toggle(li, 'is-now', !done && t.phase === 'receiving' && i === finished);
    });
    more.hidden = total <= SHOW;
    text(more, open ? 'Show fewer' : `Show all ${fmt.files(total)}`);
    el.hidden = !files.length;
  }
  update(t);
  return { el, update };
}
