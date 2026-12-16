// catdrop's window: what you start on the left, what is happening on the
// right, and the settings behind a button.

import { h, text, replace } from './dom.js';
import { takeToken, get, stream } from './api.js';
import { setHome } from './format.js';
import { SendForm, ReceiveForm, InboxForm } from './compose.js';
import { TransferList } from './transfers.js';
import { SettingsView } from './settings.js';

const root = document.getElementById('app');
const announcer = document.getElementById('announcer');

function fatal(title, body) {
  replace(root, h('main', { class: 'fatal' },
    h('h1', { class: 'fatal-title', text: title }),
    h('p', { text: body })));
}

class App {
  constructor(settings) {
    this.settings = settings;
    setHome(settings.home);
    this.transfers = new Map();

    this.banner = h('p', { class: 'banner', role: 'status', hidden: true });
    this.settingsBtn = h('button', { type: 'button', class: 'btn btn-quiet', text: 'Settings', onclick: () => this.openSettings() });
    const top = h('header', { class: 'topbar' },
      h('p', { class: 'wordmark', text: 'catdrop' }),
      this.settingsBtn);

    // Tabs: the three things to start.
    this.forms = {
      send: new SendForm(this),
      receive: new ReceiveForm(this),
      inbox: new InboxForm(this),
    };
    const labels = { send: 'Send', receive: 'Receive', inbox: 'Inbox' };
    this.tabs = {};
    this.panels = {};
    const tablist = h('div', { class: 'tabs', role: 'tablist', 'aria-label': 'What to do' });
    for (const k of Object.keys(this.forms)) {
      const tab = h('button', { type: 'button', role: 'tab', id: `tab-${k}`, class: 'tab', 'aria-controls': `panel-${k}`, text: labels[k] });
      tab.addEventListener('click', () => this.selectTab(k, true));
      tab.addEventListener('keydown', (e) => this.tabKey(e, k));
      this.tabs[k] = tab;
      this.panels[k] = h('div', { role: 'tabpanel', id: `panel-${k}`, class: 'panel', 'aria-labelledby': `tab-${k}`, tabindex: '-1' }, this.forms[k].el);
      tablist.append(tab);
    }

    this.list = new TransferList(this);
    this.desk = h('div', { class: 'desk' },
      h('section', { class: 'compose-col', 'aria-label': 'Start' }, tablist, ...Object.values(this.panels)),
      this.list.el);
    this.settingsView = null;
    this.settingsHolder = h('div', { class: 'settings-holder', hidden: true });

    replace(root, h('div', { class: 'shell' }, top, this.banner, h('main', { class: 'main' }, this.desk, this.settingsHolder)));
    this.selectTab(sessionStorage.getItem('catdrop.tab') || 'send', false);
  }

  selectTab(k, focus) {
    if (!this.forms[k]) k = 'send';
    for (const [name, tab] of Object.entries(this.tabs)) {
      const on = name === k;
      tab.setAttribute('aria-selected', on ? 'true' : 'false');
      tab.tabIndex = on ? 0 : -1;
      this.panels[name].hidden = !on;
    }
    try { sessionStorage.setItem('catdrop.tab', k); } catch { /* not kept */ }
    if (focus) this.tabs[k].focus();
  }

  tabKey(e, k) {
    const keys = Object.keys(this.tabs);
    let i = keys.indexOf(k);
    if (e.key === 'ArrowRight') i = (i + 1) % keys.length;
    else if (e.key === 'ArrowLeft') i = (i + keys.length - 1) % keys.length;
    else if (e.key === 'Home') i = 0;
    else if (e.key === 'End') i = keys.length - 1;
    else return;
    e.preventDefault();
    this.selectTab(keys[i], true);
  }

  homeFocus() {
    return this.tabs[Object.keys(this.tabs).find((k) => !this.panels[k].hidden)];
  }

  openSettings(section) {
    if (!this.settingsView) {
      this.settingsView = new SettingsView(this);
      this.settingsHolder.append(this.settingsView.el);
    }
    this.desk.hidden = true;
    this.settingsHolder.hidden = false;
    this.settingsBtn.hidden = true;
    window.scrollTo(0, 0);
    this.settingsView.show(section);
  }

  closeSettings() {
    this.settingsHolder.hidden = true;
    this.desk.hidden = false;
    this.settingsBtn.hidden = false;
    for (const f of Object.values(this.forms)) f.refresh();
    this.homeFocus().focus();
  }

  setSettings(s) {
    this.settings = s;
    setHome(s.home);
  }

  // started is told the id of a transfer the person just started, and
  // brings it into view.
  started(id) {
    this.pendingFocus = id;
    if (this.list.focus(id)) this.pendingFocus = null;
  }

  announce(msg) {
    announcer.textContent = '';
    requestAnimationFrame(() => { announcer.textContent = msg; });
  }

  // Merging an update: Files comes only when it changed, everything else is
  // whole every time.
  merge(t) {
    const prev = this.transfers.get(t.id);
    if (prev && t.files_rev === prev.files_rev && t.files === undefined) {
      t.files = prev.files;
      t.files_more = prev.files_more;
    }
    this.transfers.set(t.id, t);
    return t;
  }

  onEvent(type, data) {
    switch (type) {
      case 'snapshot':
        this.transfers.clear();
        this.list.reset(data.transfers.map((t) => this.merge(t)));
        break;
      case 'transfer':
        this.list.set(this.merge(data));
        break;
      case 'removed':
        this.transfers.delete(data.id);
        this.list.remove(data.id);
        break;
    }
    if (this.pendingFocus && this.list.focus(this.pendingFocus)) this.pendingFocus = null;
  }

  onStatus(s) {
    const msgs = {
      lost: 'Lost contact with catdrop. Trying again…',
      gone: 'catdrop has quit, so nothing here is being sent or received. Start it again with catdrop ui.',
    };
    if (s === 'unauthorized') {
      fatal('This page is from an earlier run of catdrop', 'Each run of catdrop opens its own page. Close this one and use the window catdrop opened, or run catdrop ui again.');
      return;
    }
    text(this.banner, msgs[s] || '');
    this.banner.hidden = !msgs[s];
    this.banner.classList.toggle('is-gone', s === 'gone');
  }
}

async function boot() {
  if (!takeToken()) {
    fatal('Open catdrop from its own address', 'This page needs the address catdrop printed or opened when it started. Run catdrop ui to get a fresh one.');
    return;
  }
  let settings;
  try {
    settings = await get('/api/settings');
  } catch (e) {
    if (e.status === 401) {
      fatal('This page is from an earlier run of catdrop', 'Each run of catdrop opens its own page. Close this one and use the window catdrop opened, or run catdrop ui again.');
    } else {
      fatal('catdrop is not answering', `${e.message} If you quit it, start it again with catdrop ui.`);
    }
    return;
  }
  const app = new App(settings);
  stream((type, data) => app.onEvent(type, data), (s) => app.onStatus(s));
}

boot();
