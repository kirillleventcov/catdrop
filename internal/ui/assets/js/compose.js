// The three things a person starts: sending files, opening an invitation they
// were given, and an inbox for others to send to.

import { h, text } from './dom.js';
import { post } from './api.js';
import { PathPicker, FolderField } from './pickers.js';

let uid = 0;
const nextId = (p) => `${p}-${++uid}`;

const expiries = [
  [15 * 60, '15 minutes'],
  [30 * 60, '30 minutes'],
  [60 * 60, '1 hour'],
  [4 * 3600, '4 hours'],
  [24 * 3600, '1 day'],
  [7 * 24 * 3600, '1 week'],
];

function expirySelect() {
  const id = nextId('expire');
  const select = h('select', { id, class: 'select' },
    expiries.map(([secs, label]) => h('option', { value: String(secs), selected: secs === 30 * 60, text: label })));
  const el = h('div', { class: 'field' },
    h('label', { for: id, class: 'label', text: 'Stops working after' }),
    select,
    h('p', { class: 'hint', text: 'Or sooner, when you stop it or quit catdrop. Nothing is kept anywhere afterwards.' }));
  return { el, value: () => Number(select.value) };
}

// privateSwitch is the --private option, with one honest sentence about it.
function privateSwitch(side, initial) {
  const id = nextId('private');
  const input = h('input', { id, type: 'checkbox', role: 'switch', class: 'switch', checked: !!initial, 'aria-describedby': `${id}-hint` });
  let touched = false;
  input.addEventListener('change', () => { touched = true; });
  const other = side === 'send' ? 'the person you send to' : 'the sender';
  const el = h('div', { class: 'field field-switch' },
    h('div', { class: 'switch-row' }, input, h('label', { for: id, class: 'label', text: 'Private' })),
    h('p', { class: 'hint', id: `${id}-hint`, text: `Hides your IP address from ${other}, and from the relay too when your public relays offer hops. Slower, because everything goes through the relay.` }));
  // follow keeps the switch on the saved default until the person flips it.
  const follow = (on) => { if (!touched) input.checked = !!on; };
  return { el, input, follow };
}

function formError() {
  const el = h('p', { class: 'form-error', role: 'alert', hidden: true });
  return {
    el,
    show(msg) { text(el, msg); el.hidden = !msg; },
  };
}

// setupNotice explains, when nothing is configured, why sending cannot start
// yet and takes the person to the fix.
function setupNotice(app, what) {
  return h('div', { class: 'notice', role: 'note' },
    h('p', { class: 'notice-title', text: `Before you can ${what}, catdrop needs a relay.` }),
    h('p', { text: 'A relay is a server that introduces you to the other person and passes along data it cannot read. Add a list of public relays, or one you run yourself.' }),
    h('button', { type: 'button', class: 'btn btn-primary', text: 'Set up a relay', onclick: () => app.openSettings('relay') }));
}

export class SendForm {
  constructor(app) {
    this.app = app;
    this.picker = new PathPicker({ dialogs: app.settings.dialogs, filesPurpose: 'send-files', folderPurpose: 'send-folder', listLabel: 'Files to send', onChange: () => this.err.show('') });

    const group = nextId('who');
    const radio = (value, label, hint, checked) => {
      const id = nextId('r');
      const input = h('input', { type: 'radio', name: group, id, value, checked, 'aria-describedby': `${id}-h` });
      return { input, el: h('div', { class: 'choice' }, input, h('label', { for: id, text: label }), h('p', { class: 'hint', id: `${id}-h`, text: hint })) };
    };
    this.one = radio('one', 'One person', 'The first person to open it is the only one it will ever serve.', true);
    this.some = radio('some', 'A number of people', 'The first that many to open it, and nobody after them.', false);
    this.any = radio('any', 'Anyone with the invitation', 'Whoever has it, until it stops working. Share it the way you would a public link.', false);
    const countId = nextId('count');
    this.count = h('input', { id: countId, type: 'number', class: 'input input-count', min: '2', max: '1000', value: '2', inputmode: 'numeric', 'aria-label': 'How many people' });
    // The number sits on the option's own line, after its label.
    const someLabel = this.some.el.querySelector('label');
    const line = h('span', { class: 'choice-line' });
    someLabel.replaceWith(line);
    line.append(someLabel, this.count);
    // Typing a number picks the option it belongs to.
    this.count.addEventListener('focus', () => { this.some.input.checked = true; });

    this.expiry = expirySelect();
    this.priv = privateSwitch('send', app.settings.private);
    this.err = formError();
    this.submit = h('button', { type: 'submit', class: 'btn btn-primary btn-wide', text: 'Create invitation' });
    this.notice = h('div', { class: 'notice-slot' });

    this.el = h('form', { class: 'compose', 'aria-label': 'Send files', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.start(); } },
      this.notice,
      h('fieldset', { class: 'group' }, h('legend', { class: 'legend', text: 'Files' }), this.picker.el),
      h('fieldset', { class: 'group' }, h('legend', { class: 'legend', text: 'Who it is for' }), this.one.el, this.some.el, this.any.el),
      h('div', { class: 'group' }, this.expiry.el, this.priv.el),
      this.err.el,
      this.submit);
    this.refresh();
  }

  refresh() {
    const s = this.app.settings;
    this.notice.replaceChildren(...(s.ready ? [] : [setupNotice(this.app, 'send')]));
    this.submit.disabled = !s.ready;
    this.picker.setDialogs(s.dialogs);
    this.priv.follow(s.private);
  }

  recipients() {
    if (this.any.input.checked) return 0;
    if (this.one.input.checked) return 1;
    const n = Math.floor(Number(this.count.value));
    return Number.isFinite(n) ? n : NaN;
  }

  async start() {
    this.err.show('');
    const paths = this.picker.paths();
    if (!paths.length) {
      this.err.show('Add the files or folders to send first.');
      return;
    }
    const n = this.recipients();
    if (Number.isNaN(n) || (this.some.input.checked && (n < 2 || n > 1000))) {
      this.err.show('The number of people is from 2 to 1000.');
      this.count.focus();
      return;
    }
    this.submit.disabled = true;
    try {
      const { id } = await post('/api/send', { paths, recipients: n, private: this.priv.input.checked, expire: this.expiry.value() });
      this.picker.clear();
      this.app.started(id);
    } catch (e) {
      this.err.show(e.message);
    } finally {
      this.submit.disabled = !this.app.settings.ready;
    }
  }
}

export class ReceiveForm {
  constructor(app) {
    this.app = app;
    const id = nextId('inv');
    this.input = h('textarea', { id, class: 'input input-code', rows: '4', spellcheck: 'false', autocomplete: 'off', autocapitalize: 'off', placeholder: 'catdrop1_… or https://…', 'aria-describedby': `${id}-h` });
    this.priv = privateSwitch('receive', app.settings.private);
    this.err = formError();
    this.submit = h('button', { type: 'submit', class: 'btn btn-primary btn-wide', text: 'Open invitation' });
    this.input.addEventListener('input', () => this.err.show(''));
    this.input.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' && !e.shiftKey) {
        e.preventDefault();
        this.start();
      }
    });
    this.el = h('form', { class: 'compose', 'aria-label': 'Receive files', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.start(); } },
      h('div', { class: 'group' },
        h('div', { class: 'field' },
          h('label', { for: id, class: 'label', text: 'Invitation' }),
          this.input,
          h('p', { class: 'hint', id: `${id}-h`, text: 'Paste what the sender gave you. You see what is on offer, and choose where to save it, before anything is downloaded.' }))),
      h('div', { class: 'group' }, this.priv.el),
      this.err.el,
      this.submit);
  }

  refresh() { this.priv.follow(this.app.settings.private); }

  async start() {
    this.err.show('');
    const invitation = this.input.value.trim();
    if (!invitation) {
      this.err.show('Paste the invitation you were given first.');
      this.input.focus();
      return;
    }
    this.submit.disabled = true;
    try {
      const { id } = await post('/api/open', { invitation, private: this.priv.input.checked });
      this.input.value = '';
      this.app.started(id);
    } catch (e) {
      this.err.show(e.message);
      this.input.focus();
    } finally {
      this.submit.disabled = false;
    }
  }
}

export class InboxForm {
  constructor(app) {
    this.app = app;
    this.folder = new FolderField({ dialogs: app.settings.dialogs, purpose: 'inbox-folder', value: app.settings.effective_download_dir, onChange: () => { this.touched = true; } });
    const group = nextId('who');
    const radio = (value, label, hint, checked) => {
      const id = nextId('r');
      const input = h('input', { type: 'radio', name: group, id, value, checked, 'aria-describedby': `${id}-h` });
      return { input, el: h('div', { class: 'choice' }, input, h('label', { for: id, text: label }), h('p', { class: 'hint', id: `${id}-h`, text: hint })) };
    };
    this.one = radio('one', 'One person', 'The first person to open it, and nobody else. It stops working once they have sent their files.', true);
    this.any = radio('any', 'Anyone with the invitation', 'Whoever has it can send you files until it stops working.', false);
    this.expiry = expirySelect();
    this.priv = privateSwitch('send', app.settings.private);
    this.err = formError();
    this.submit = h('button', { type: 'submit', class: 'btn btn-primary btn-wide', text: 'Create inbox invitation' });
    this.notice = h('div', { class: 'notice-slot' });
    this.el = h('form', { class: 'compose', 'aria-label': 'Inbox', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.start(); } },
      this.notice,
      h('p', { class: 'lead', text: 'Let someone send files to you. You get an invitation to give them, and what they send lands in this folder.' }),
      h('fieldset', { class: 'group' }, h('legend', { class: 'legend', text: 'Folder' }), this.folder.el),
      h('fieldset', { class: 'group' }, h('legend', { class: 'legend', text: 'Who can send' }), this.one.el, this.any.el),
      h('div', { class: 'group' }, this.expiry.el, this.priv.el),
      this.err.el,
      this.submit);
    this.refresh();
  }

  refresh() {
    const s = this.app.settings;
    this.notice.replaceChildren(...(s.ready ? [] : [setupNotice(this.app, 'open an inbox')]));
    this.submit.disabled = !s.ready;
    this.folder.setDialogs(s.dialogs);
    this.priv.follow(s.private);
    if (!this.touched) this.folder.set(s.effective_download_dir, false);
  }

  async start() {
    this.err.show('');
    if (!this.folder.value) {
      this.err.show('Choose the folder that files sent to you go in.');
      return;
    }
    this.submit.disabled = true;
    try {
      const { id } = await post('/api/inbox', { dir: this.folder.value, anyone: this.any.input.checked, private: this.priv.input.checked, expire: this.expiry.value() });
      this.app.started(id);
    } catch (e) {
      this.err.show(e.message);
    } finally {
      this.submit.disabled = !this.app.settings.ready;
    }
  }
}
