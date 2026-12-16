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
    this.refresh = h('button', { type: 'button', class: 'btn btn-quiet', text: 'Check the lists again', onclick: () => this.loadNodes(true) });

    // A relay of one's own.
    this.relay = field({ name: 'relay', label: 'Relay hostname', hint: 'A relay you run, such as derp.example.com. When set, it is used instead of public relays.', value: s.relay, placeholder: 'derp.example.com' });
    this.region = field({ name: 'relay_region', label: 'Or a relay region file', hint: 'For a relay that needs more than a hostname, such as a test relay on this computer: the full path of its region file.', value: s.relay_region, placeholder: '/path/to/region.json' });
    this.broker = field({ name: 'broker', label: 'Short links', hint: 'Where to keep short links to your invitations, such as https://catdrop.example. Leave empty to use what your public relay offers, if anything.', value: s.broker, placeholder: 'https://catdrop.example' });
    this.ca = field({ name: 'ca', label: 'Certificate file', hint: 'Only for a relay of your own whose certificate nobody else vouches for, such as a test relay on this computer: the full path of its certificate file.', value: s.ca, placeholder: '/path/to/dev-cert.pem' });
    this.ownSave = h('button', { type: 'submit', class: 'btn btn-primary', text: 'Save' });
    this.ownMsg = h('p', { class: 'saved-note', role: 'status' });
    const ownForm = h('form', { class: 'own-relay', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.saveOwn(); } },
      this.relay.el, this.region.el, this.broker.el, this.ca.el, h('div', { class: 'btn-row' }, this.ownSave, this.ownMsg));

    // Downloads.
    this.download = new FolderField({ dialogs: s.dialogs, purpose: 'download-folder', value: s.effective_download_dir, onChange: (v) => this.save({ download_dir: v }, this.dlMsg) });
    this.dlMsg = h('p', { class: 'saved-note', role: 'status' });

    // Privacy.
    const privId = nextId('priv');
    this.priv = h('input', { id: privId, type: 'checkbox', role: 'switch', class: 'switch', checked: !!s.private, 'aria-describedby': `${privId}-h` });
    this.priv.addEventListener('change', () => this.save({ private: this.priv.checked }, this.privMsg));
    this.privMsg = h('p', { class: 'saved-note', role: 'status' });

    this.footer = h('p', { class: 'hint settings-foot' });

    this.el = h('div', { class: 'settings' },
      h('div', { class: 'view-head' }, this.heading, this.close),
      h('section', { class: 'settings-section', id: 'settings-relay', 'aria-labelledby': 'set-relay-h' },
        h('h2', { id: 'set-relay-h', class: 'section-title', text: 'Where you meet the other person' }),
        h('p', { class: 'lead', text: 'Every transfer starts at a relay: a server that introduces you to the other person and passes along data it cannot read. Use public relays from a list you trust, or a relay you run.' }),
        h('h3', { class: 'sub-title', text: 'Public relays' }),
        this.registries, regForm,
        h('div', { class: 'nodes-wrap' }, this.nodesNote, this.nodes, this.refresh),
        h('h3', { class: 'sub-title', text: 'A relay of your own' }),
        ownForm),
      h('section', { class: 'settings-section', 'aria-labelledby': 'set-dl-h' },
        h('h2', { id: 'set-dl-h', class: 'section-title', text: 'Downloads' }),
        h('p', { class: 'hint', text: 'Where received files go, unless you choose another folder when saving them.' }),
        this.download.el, this.dlMsg),
      h('section', { class: 'settings-section', 'aria-labelledby': 'set-priv-h' },
        h('h2', { id: 'set-priv-h', class: 'section-title', text: 'Privacy' }),
        h('div', { class: 'field field-switch' },
          h('div', { class: 'switch-row' }, this.priv, h('label', { for: privId, class: 'label', text: 'Private by default' })),
          h('p', { class: 'hint', id: `${privId}-h`, text: 'Starts every transfer with Private switched on. You can still switch it off for one transfer. Private hides your IP address from the other person, and from the relay when your public relays offer hops, at the cost of speed.' }),
          this.privMsg)),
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
    const extra = [];
    if (s.node) extra.push(`prefers the relay ${s.node}`);
    if (s.hops?.length) extra.push(`uses the hops ${s.hops.join(', ')} for private transfers`);
    if (s.via) extra.push('reaches relays through a proxy for private transfers');
    text(this.footer, `Settings are saved in ${fmt.tilde(s.config_path)}.${extra.length ? ` They also say catdrop ${fmt.list(extra)}; change that with catdrop config.` : ''}`);
  }

  show(section) {
    this.render();
    this.loadNodes(false);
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
    text(this.nodesNote, refresh ? 'Checking the lists…' : 'Loading the relays on your lists…');
    this.refresh.disabled = true;
    try {
      const res = await get(`/api/nodes${refresh ? '?refresh=1' : ''}`);
      replace(this.nodes, res.nodes.map((n) => h('li', { class: 'node' },
        h('span', { class: 'node-name', text: n.name }),
        h('span', { class: 'node-who', text: [n.operator, n.country].filter(Boolean).join(', ') }),
        h('span', { class: 'node-can' },
          h('span', { class: n.hop ? 'cap is-yes' : 'cap', text: n.hop ? 'Has a hop' : 'No hop' }),
          h('span', { class: n.short_links ? 'cap is-yes' : 'cap', text: n.short_links ? 'Makes short links' : 'No short links' })))));
      const warn = res.error || (res.warnings || []).join(' ');
      text(this.nodesNote, res.nodes.length ? `${res.nodes.length === 1 ? 'One relay' : `${res.nodes.length} relays`} on your lists.${warn ? ` ${warn}` : ''}` : `Your lists name no relays catdrop can use. ${warn}`);
    } catch (e) {
      text(this.nodesNote, e.message);
    } finally {
      this.refresh.disabled = false;
    }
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

  async saveOwn() {
    for (const f of [this.relay, this.region, this.broker, this.ca]) f.error('');
    text(this.ownMsg, '');
    this.ownSave.disabled = true;
    try {
      const s = await post('/api/settings', { relay: this.relay.input.value, relay_region: this.region.input.value, broker: this.broker.input.value, ca: this.ca.input.value });
      this.app.setSettings(s);
      this.relay.input.value = s.relay;
      this.region.input.value = s.relay_region;
      this.broker.input.value = s.broker;
      this.ca.input.value = s.ca;
      text(this.ownMsg, 'Saved.');
      this.render();
    } catch (e) {
      const f = { relay: this.relay, relay_region: this.region, broker: this.broker, ca: this.ca }[e.field];
      if (f) {
        f.error(e.message);
        f.input.focus();
      } else {
        text(this.ownMsg, e.message);
      }
    } finally {
      this.ownSave.disabled = false;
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
