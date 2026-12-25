// Settings: where to meet the other person, where downloads go, and whether
// transfers are private unless said otherwise.

import { h, text, replace } from './dom.js';
import { get, post } from './api.js';
import { FolderField } from './pickers.js';
import * as fmt from './format.js';

let uid = 0;
const nextId = (p) => `${p}-${++uid}`;

function field({ label, hint, value, placeholder, name }) {
  const id = nextId(name);
  const input = h('input', { id, name, class: 'input', type: 'text', spellcheck: 'false', autocomplete: 'off', autocapitalize: 'off', value: value || '', placeholder, 'aria-describedby': `${id}-h ${id}-e` });
  const err = h('p', { class: 'field-error', id: `${id}-e` });
  const el = h('div', { class: 'field' }, h('label', { for: id, class: 'label', text: label }), input, h('p', { class: 'hint', id: `${id}-h`, text: hint }), err);
  return {
    el, input,
    error(msg) {
      text(err, msg || '');
      if (msg) input.setAttribute('aria-invalid', 'true');
      else input.removeAttribute('aria-invalid');
    },
  };
}

export class SettingsView {
  constructor(app) {
    this.app = app;
    const s = app.settings;

    this.close = h('button', { type: 'button', class: 'btn', text: 'Done', onclick: () => app.closeSettings() });
    this.heading = h('h1', { class: 'view-title', tabindex: '-1', text: 'Settings' });

    // Public relays, from registries.
    this.registries = h('ul', { class: 'registries', 'aria-label': 'Lists of public relays' });
    const addId = nextId('reg');
    this.regInput = h('input', { id: addId, class: 'input', type: 'text', spellcheck: 'false', autocomplete: 'off', placeholder: 'https://example.org/nodes.json#regkey:…', 'aria-describedby': `${addId}-h ${addId}-e` });
    this.regErr = h('p', { class: 'field-error', id: `${addId}-e`, role: 'alert' });
    this.regAdd = h('button', { type: 'submit', class: 'btn', text: 'Add list' });
    const regForm = h('form', { class: 'field', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.addRegistry(); } },
      h('label', { for: addId, class: 'label', text: 'Add a list of public relays' }),
      h('div', { class: 'typed-row' }, this.regInput, this.regAdd),
      h('p', { class: 'hint', id: `${addId}-h`, text: 'Paste its whole address, including the part after #: that is the key catdrop checks the list against. Only add lists from people you trust; they decide which relays you are offered.' }),
      this.regErr);
    this.nodes = h('ul', { class: 'nodes', 'aria-label': 'Public relays on your lists' });
    this.nodesNote = h('p', { class: 'hint' });
    this.refresh = h('button', { type: 'button', class: 'btn', text: 'Check them now', onclick: () => this.loadNodes(true) });
    this.nodeMsg = h('p', { class: 'saved-note', role: 'status' });

    // A relay of one's own.
    this.relay = field({ name: 'relay', label: 'Relay hostname', hint: 'A relay you run, such as derp.example.com. When set, it is used instead of public relays.', value: s.relay, placeholder: 'derp.example.com' });
    this.region = field({ name: 'relay_region', label: 'Or a relay region file', hint: 'For a relay that needs more than a hostname, such as a test relay on this computer: the full path of its region file.', value: s.relay_region, placeholder: '/path/to/region.json' });
    this.broker = field({ name: 'broker', label: 'Short links', hint: 'Where to keep short links to your invitations, such as https://catdrop.example. Leave empty to use what your public relay offers, if anything.', value: s.broker, placeholder: 'https://catdrop.example' });
    this.ca = field({ name: 'ca', label: 'Certificate file', hint: 'Only for a relay of your own whose certificate nobody else vouches for, such as a test relay on this computer: the full path of its certificate file.', value: s.ca, placeholder: '/path/to/dev-cert.pem' });
    this.ownSave = h('button', { type: 'submit', class: 'btn btn-primary', text: 'Save' });
    this.ownMsg = h('p', { class: 'saved-note', role: 'status' });
    const ownForm = h('form', { class: 'own-relay', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.saveFields({ relay: this.relay, relay_region: this.region, broker: this.broker, ca: this.ca }, this.ownSave, this.ownMsg); } },
      this.relay.el, this.region.el, this.broker.el, this.ca.el, h('div', { class: 'btn-row' }, this.ownSave, this.ownMsg));

    // Downloads.
    this.download = new FolderField({ dialogs: s.dialogs, purpose: 'download-folder', value: s.effective_download_dir, onChange: (v) => this.save({ download_dir: v }, this.dlMsg) });
    this.dlMsg = h('p', { class: 'saved-note', role: 'status' });

    // Privacy.
    const privId = nextId('priv');
    this.priv = h('input', { id: privId, type: 'checkbox', role: 'switch', class: 'switch', checked: !!s.private, 'aria-describedby': `${privId}-h` });
    this.priv.addEventListener('change', () => this.save({ private: this.priv.checked }, this.privMsg));
    this.privMsg = h('p', { class: 'saved-note', role: 'status' });
    this.hops = field({ name: 'hops', label: 'Hops', hint: 'Servers to pass through on the way to the relay, in order, so that it sees the last of them and not you. Leave empty to have catdrop pick two from your lists.', value: s.hops, placeholder: 'hop1.example, hop2.example' });
    this.via = field({ name: 'via', label: 'Or a proxy', hint: 'A SOCKS5 proxy to go through instead, such as Tor on this computer.', value: s.via, placeholder: 'socks5://127.0.0.1:9050' });
    this.routeSave = h('button', { type: 'submit', class: 'btn', text: 'Save' });
    this.routeMsg = h('p', { class: 'saved-note', role: 'status' });
    const routeForm = h('form', { class: 'own-relay', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.saveFields({ hops: this.hops, via: this.via }, this.routeSave, this.routeMsg); } },
      this.hops.el, this.via.el, h('div', { class: 'btn-row' }, this.routeSave, this.routeMsg));

    // This computer's key.
    this.key = h('code', { class: 'own-key', tabindex: '0', 'aria-label': 'This computer’s public key' });
    this.keyCopy = h('button', { type: 'button', class: 'btn', text: 'Copy', disabled: true, onclick: () => this.copyKey() });
    this.keyErr = h('p', { class: 'field-error', role: 'alert' });

    this.footer = h('p', { class: 'hint settings-foot' });

    // A section is its name and what it is for, and beside that its controls.
    const section = (id, title, about, ...body) => h('section', { class: 'settings-section', 'aria-labelledby': `${id}-h` },
      h('div', { class: 'section-about' }, h('h2', { id: `${id}-h`, class: 'section-title', text: title }), h('p', { class: 'hint', text: about })),
      h('div', { class: 'section-body' }, body));

    this.el = h('div', { class: 'settings' },
      h('div', { class: 'view-head' }, this.heading, this.close),
      section('set-public', 'Public relays', 'Every transfer starts at a relay: a server that introduces you to the other person and passes along data it cannot read. Use relays from a list you trust, or one you run.',
        this.registries, regForm,
        h('div', { class: 'nodes-wrap' }, this.nodesNote, this.nodes, h('div', { class: 'btn-row' }, this.refresh, this.nodeMsg))),
      section('set-own', 'A relay of your own', 'If you run a relay, catdrop uses it instead of the public ones.', ownForm),
      section('set-dl', 'Downloads', 'Where received files go, unless you choose another folder when saving them.', this.download.el, this.dlMsg),
      section('set-priv', 'Privacy', 'Private hides your IP address from the other person and, when it can go through hops or a proxy, from the relay too. It is slower.',
        h('div', { class: 'field field-switch' },
          h('div', { class: 'switch-row' }, this.priv, h('label', { for: privId, class: 'label', text: 'Private by default' })),
          h('p', { class: 'hint', id: `${privId}-h`, text: 'Starts every transfer with Private switched on. You can still switch it off for one transfer.' }),
          this.privMsg),
        h('details', { class: 'details more' }, h('summary', { text: 'Choose the route yourself' }), h('div', { class: 'more-body' }, routeForm))),
      section('set-key', 'Your key', 'For somebody who wants to send to you and nobody else: give them this, and they add it under More options. It is not a secret.',
        h('div', { class: 'key-row' }, this.key, this.keyCopy), this.keyErr),
      this.footer);

    this.render();
  }

  render() {
    const s = this.app.settings;
    replace(this.registries, s.registries.map((r) => h('li', { class: 'registry' },
      h('span', { class: 'registry-url', text: r.url }),
      h('button', { type: 'button', class: 'btn btn-quiet', 'aria-label': `Remove ${r.url}`, text: 'Remove', onclick: (e) => this.removeRegistry(r.url, e.currentTarget) }))));
    if (!s.registries.length) this.registries.append(h('li', { class: 'registry is-empty', text: 'No lists yet.' }));
    this.refresh.hidden = !s.registries.length;
    text(this.footer, `Settings are saved in ${fmt.tilde(s.config_path)}. The catdrop command uses the same ones.`);
  }

  show(section) {
    this.render();
    this.loadNodes(false);
    this.loadKey();
    if (section === 'relay') {
      const target = this.app.settings.registries.length ? this.relay.input : this.regInput;
      target.focus();
    } else {
      this.heading.focus();
    }
  }

  async loadNodes(refresh) {
    const s = this.app.settings;
    if (!s.registries.length) {
      replace(this.nodes);
      text(this.nodesNote, '');
      return;
    }
    text(this.nodesNote, refresh ? 'Fetching the lists and asking each relay to answer…' : 'Loading the relays on your lists…');
    this.refresh.disabled = true;
    try {
      const res = await get(`/api/nodes${refresh ? '?refresh=1' : ''}`);
      this.renderNodes(res.nodes);
      const warn = res.error || (res.warnings || []).join(' ');
      const untimed = res.untimed ? ' They were not timed, because transfers are private and asking would show each of them this computer’s IP address.' : '';
      text(this.nodesNote, res.nodes.length ? `${res.nodes.length === 1 ? 'There is one relay' : `There are ${res.nodes.length} relays`} on your lists. Which should catdrop use?${untimed}${warn ? ` ${warn}` : ''}` : `Your lists name no relays catdrop can use. ${warn}`);
    } catch (e) {
      text(this.nodesNote, e.message);
    } finally {
      this.refresh.disabled = false;
    }
  }

  // renderNodes lists the relays as a choice: the nearest, or one by name.
  renderNodes(nodes) {
    const group = nextId('node');
    const want = this.app.settings.node;
    const row = (value, name, who, can, answer) => {
      const id = nextId('n');
      return h('li', { class: 'node' },
        h('input', { type: 'radio', name: group, id, checked: want === value, onchange: () => this.save({ node: value }, this.nodeMsg) }),
        h('label', { for: id, class: 'node-label' }, h('span', { class: 'node-name', text: name }), h('span', { class: 'node-who', text: who })),
        h('span', { class: 'node-can', text: can }),
        h('span', { class: answer === 'no answer' ? 'node-answer is-silent' : 'node-answer', text: answer }));
    };
    const rows = nodes.map((n) => row(n.name, n.name, [n.operator, n.country].filter(Boolean).join(', '),
      [n.hop && 'hop', n.short_links && 'short links'].filter(Boolean).join(', '),
      n.silent ? 'no answer' : n.latency_ms ? `${n.latency_ms} ms` : ''));
    // A preference for a relay no list names any more is still shown, so
    // that it can be seen and changed.
    if (want && !nodes.some((n) => n.name === want)) rows.push(row(want, want, 'not on your lists', '', ''));
    replace(this.nodes, nodes.length || want ? [row('', 'The nearest', 'chosen anew for each transfer', '', ''), rows] : []);
  }

  async loadKey() {
    if (this.key.textContent) return;
    try {
      const { key } = await get('/api/key');
      text(this.key, key);
      this.keyCopy.disabled = false;
    } catch (e) {
      text(this.keyErr, e.message);
    }
  }

  async copyKey() {
    try {
      await navigator.clipboard.writeText(this.key.textContent);
    } catch {
      const r = document.createRange();
      r.selectNodeContents(this.key);
      getSelection().removeAllRanges();
      getSelection().addRange(r);
      text(this.keyErr, 'Could not reach the clipboard. The key is selected; copy it by hand.');
      return;
    }
    text(this.keyCopy, 'Copied');
    this.app.announce('Key copied.');
    setTimeout(() => text(this.keyCopy, 'Copy'), 2000);
  }

  async addRegistry() {
    const address = this.regInput.value.trim();
    text(this.regErr, '');
    if (!address) {
      text(this.regErr, 'Paste the address of a list first.');
      this.regInput.focus();
      return;
    }
    this.regAdd.disabled = true;
    text(this.regAdd, 'Checking…');
    try {
      const res = await post('/api/registries', { address });
      this.regInput.value = '';
      this.app.setSettings(res.settings);
      this.render();
      this.loadNodes(false);
      this.app.announce(`Added. The list names ${res.nodes === 1 ? 'one relay' : `${res.nodes} relays`}.`);
    } catch (e) {
      text(this.regErr, e.message);
      this.regInput.focus();
    } finally {
      this.regAdd.disabled = false;
      text(this.regAdd, 'Add list');
    }
  }

  async removeRegistry(url, button) {
    button.disabled = true;
    try {
      const s = await post('/api/registries/remove', { url });
      this.app.setSettings(s);
      this.render();
      this.loadNodes(false);
      this.regInput.focus();
      this.app.announce('List removed.');
    } catch (e) {
      button.disabled = false;
      text(this.regErr, e.message);
    }
  }

  // saveFields saves the text fields of one form, showing what is wrong with
  // one beside it.
  async saveFields(fields, button, note) {
    for (const f of Object.values(fields)) f.error('');
    text(note, '');
    button.disabled = true;
    try {
      const s = await post('/api/settings', Object.fromEntries(Object.entries(fields).map(([k, f]) => [k, f.input.value])));
      this.app.setSettings(s);
      for (const [k, f] of Object.entries(fields)) f.input.value = s[k];
      text(note, 'Saved.');
      setTimeout(() => text(note, ''), 2500);
      this.render();
    } catch (e) {
      const f = fields[e.field];
      if (f) {
        f.error(e.message);
        f.input.focus();
      } else {
        text(note, e.message);
      }
    } finally {
      button.disabled = false;
    }
  }

  async save(change, note) {
    text(note, '');
    try {
      const s = await post('/api/settings', change);
      this.app.setSettings(s);
      text(note, 'Saved.');
      setTimeout(() => text(note, ''), 2500);
    } catch (e) {
      text(note, e.message);
    }
  }
}
