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
  const other = { send: 'the person you send to', receive: 'the sender', inbox: 'whoever sends to you' }[side];
  const el = h('div', { class: 'field field-switch' },
    h('div', { class: 'switch-row' }, input, h('label', { for: id, class: 'label', text: 'Private' })),
    h('p', { class: 'hint', id: `${id}-hint`, text: `Hides your IP address from ${other}, and from the relay too when your public relays offer hops. Slower, because everything goes through the relay.` }));
  // follow keeps the switch on the saved default until the person flips it.
  const follow = (on) => { if (!touched) input.checked = !!on; };
  return { el, input, follow };
}

// whoChoice asks how many people an invitation is for. texts are the hints
// under "one", "some" and "any".
function whoChoice(legend, texts) {
  const group = nextId('who');
  const radio = (value, label, hint, checked) => {
    const id = nextId('r');
    const input = h('input', { type: 'radio', name: group, id, value, checked, 'aria-describedby': `${id}-h` });
    return { input, el: h('div', { class: 'choice' }, input, h('label', { for: id, text: label }), h('p', { class: 'hint', id: `${id}-h`, text: hint })) };
  };
  const one = radio('one', 'One person', texts.one, true);
  const some = radio('some', 'A number of people', texts.some, false);
  const any = radio('any', 'Anyone with the invitation', texts.any, false);
  const count = h('input', { id: nextId('count'), type: 'number', class: 'input input-count', min: '2', max: '1000', value: '2', inputmode: 'numeric', 'aria-label': 'How many people' });
  // The number sits on the option's own line, after its label.
  const someLabel = some.el.querySelector('label');
  const line = h('span', { class: 'choice-line' });
  someLabel.replaceWith(line);
  line.append(someLabel, count);
  // Typing a number picks the option it belongs to.
  count.addEventListener('focus', () => { some.input.checked = true; });
  return {
    el: h('fieldset', { class: 'group' }, h('legend', { class: 'legend', text: legend }), one.el, some.el, any.el),
    // read returns how many people, 0 for anyone, or null having pointed at
    // what is wrong.
    read(err) {
      if (any.input.checked) return 0;
      if (one.input.checked) return 1;
      const n = Math.floor(Number(count.value));
      if (n >= 2 && n <= 1000) return n;
      err.show('The number of people is from 2 to 1000.');
      count.focus();
      return null;
    },
  };
}

// moreOptions holds what most transfers do not need: the note the other
// person reads first and, when sending, a list of the only people to admit.
function moreOptions({ note, keys }) {
  const noteId = nextId('note');
  const noteInput = h('input', { id: noteId, class: 'input', type: 'text', maxlength: '200', autocomplete: 'off', placeholder: note.placeholder, 'aria-describedby': `${noteId}-h ${noteId}-e` });
  const noteErr = h('p', { class: 'field-error', id: `${noteId}-e`, role: 'alert' });
  const parts = [h('div', { class: 'field' },
    h('label', { for: noteId, class: 'label', text: 'Note' }), noteInput,
    h('p', { class: 'hint', id: `${noteId}-h`, text: note.hint }), noteErr)];
  let keysInput;
  let keysErr;
  if (keys) {
    const id = nextId('keys');
    keysInput = h('textarea', { id, class: 'input input-code', rows: '2', spellcheck: 'false', autocomplete: 'off', autocapitalize: 'off', placeholder: 'nodekey:…', 'aria-describedby': `${id}-h ${id}-e` });
    keysErr = h('p', { class: 'field-error', id: `${id}-e`, role: 'alert' });
    parts.push(h('div', { class: 'field' },
      h('label', { for: id, class: 'label', text: 'Only these people' }), keysInput,
      h('p', { class: 'hint', id: `${id}-h`, text: 'Their public keys, one to a line. Nobody else can connect, even with the invitation. They find theirs in Settings, or with catdrop key; someone using a browser has none.' }), keysErr));
  }
  const el = h('details', { class: 'details more' }, h('summary', { text: 'More options' }), h('div', { class: 'more-body' }, parts));
  return {
    el,
    read() {
      text(noteErr, '');
      if (keysErr) text(keysErr, '');
      return { hint: noteInput.value.trim(), ...(keysInput && { allow: keysInput.value.split(/[\s,]+/).filter(Boolean) }) };
    },
    // fail shows an error beside the field it is about, and says if it did.
    fail(e) {
      const [input, err] = { hint: [noteInput, noteErr], allow: [keysInput, keysErr] }[e.field] || [];
      if (!input) return false;
      el.open = true;
      text(err, e.message);
      input.focus();
      return true;
    },
    clear() {
      noteInput.value = '';
      if (keysInput) keysInput.value = '';
      el.open = false;
    },
  };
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

    this.who = whoChoice('Who it is for', {
      one: 'The first person to open it is the only one it will ever serve.',
      some: 'The first that many to open it, and nobody after them.',
      any: 'Whoever has it, until it stops working. Share it the way you would a public link.',
    });
    this.more = moreOptions({
      keys: true,
      note: { placeholder: 'Photos from Saturday', hint: 'What they read before they connect. Left empty, it says how many files there are and how big. Anyone holding the invitation can read it.' },
    });
    this.expiry = expirySelect();
    this.priv = privateSwitch('send', app.settings.private);
    this.err = formError();
    this.submit = h('button', { type: 'submit', class: 'btn btn-primary btn-wide', text: 'Create invitation' });
    this.notice = h('div', { class: 'notice-slot' });

    this.el = h('form', { class: 'compose', 'aria-label': 'Send files', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.start(); } },
      this.notice,
      h('fieldset', { class: 'group' }, h('legend', { class: 'legend', text: 'Files' }), this.picker.el),
      this.who.el,
      h('div', { class: 'group' }, this.expiry.el, this.priv.el, this.more.el),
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

  async start() {
    this.err.show('');
    const paths = this.picker.paths();
    if (!paths.length) {
      this.err.show('Add the files or folders to send first.');
      return;
    }
    const recipients = this.who.read(this.err);
    if (recipients === null) return;
    this.submit.disabled = true;
    try {
      const { id } = await post('/api/send', { paths, recipients, private: this.priv.input.checked, expire: this.expiry.value(), ...this.more.read() });
      this.picker.clear();
      this.more.clear();
      this.app.started(id);
    } catch (e) {
      if (!this.more.fail(e)) this.err.show(e.message);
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
    this.who = whoChoice('Who can send', {
      one: 'The first person to open it, and nobody else. It stops working once they have sent their files.',
      some: 'The first that many to open it. It stops working once they have all sent something.',
      any: 'Whoever has it can send you files until it stops working.',
    });
    this.more = moreOptions({ note: { placeholder: 'Your homework, by Friday', hint: 'What they read before they connect. Anyone holding the invitation can read it.' } });
    this.expiry = expirySelect();
    this.priv = privateSwitch('inbox', app.settings.private);
    this.err = formError();
    this.submit = h('button', { type: 'submit', class: 'btn btn-primary btn-wide', text: 'Create inbox invitation' });
    this.notice = h('div', { class: 'notice-slot' });
    this.el = h('form', { class: 'compose', 'aria-label': 'Inbox', novalidate: true, onsubmit: (e) => { e.preventDefault(); this.start(); } },
      this.notice,
      h('p', { class: 'lead', text: 'Let someone send files to you. You get an invitation to give them, and what they send lands in this folder.' }),
      h('fieldset', { class: 'group' }, h('legend', { class: 'legend', text: 'Folder' }), this.folder.el),
      this.who.el,
      h('div', { class: 'group' }, this.expiry.el, this.priv.el, this.more.el),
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
    const recipients = this.who.read(this.err);
    if (recipients === null) return;
    this.submit.disabled = true;
    try {
      const { id } = await post('/api/inbox', { dir: this.folder.value, recipients, anyone: recipients === 0, private: this.priv.input.checked, expire: this.expiry.value(), ...this.more.read() });
      this.more.clear();
      this.app.started(id);
    } catch (e) {
      if (!this.more.fail(e)) this.err.show(e.message);
    } finally {
      this.submit.disabled = !this.app.settings.ready;
    }
  }
}
