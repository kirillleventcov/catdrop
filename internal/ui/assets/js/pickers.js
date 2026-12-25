// Choosing files and folders: the system's own dialogs when there are any,
// and a typed path when there are not.

import { h, replace, text } from './dom.js';
import { post } from './api.js';
import * as fmt from './format.js';

let uid = 0;
const nextId = (p) => `${p}-${++uid}`;

// askDialog opens the system dialog for purpose. It resolves to entries, to
// [] if the person cancelled, or to null if there is no dialog to show.
async function askDialog(purpose) {
  const res = await post('/api/dialog', { purpose });
  if (res.unavailable) return null;
  if (res.cancelled) return [];
  return res.entries || [];
}

function describe(e) {
  if (e.error) return e.error;
  if (e.dir) {
    const n = e.approx ? `${e.files}+ files` : fmt.files(e.files);
    return `${n}, ${bytes(e)}`;
  }
  return bytes(e);
}
const bytes = (e) => (e.approx ? `over ${fmt.bytes(e.size)}` : fmt.bytes(e.size));

// waitNote says where a dialog went, if it is slow to come back: macOS can
// open it behind the browser.
function waitNote() {
  const note = h('p', { class: 'note', hidden: true, text: 'The dialog is open. If you cannot see it, it may be behind this window.' });
  let timer;
  return {
    el: note,
    start() { timer = setTimeout(() => { note.hidden = false; }, 1500); },
    stop() { clearTimeout(timer); note.hidden = true; },
  };
}

// typedPath is the fallback: a field for a full path, and an Add button.
function typedPath({ label, button, onAdd, placeholder }) {
  const id = nextId('path');
  const input = h('input', { id, type: 'text', class: 'input', spellcheck: 'false', autocomplete: 'off', autocapitalize: 'off', placeholder });
  const error = h('p', { class: 'field-error', id: `${id}-err`, role: 'alert' });
  const submit = async () => {
    text(error, '');
    const v = input.value.trim();
    if (!v) {
      text(error, 'Type or paste a full path first.');
      input.focus();
      return;
    }
    const msg = await onAdd(v);
    if (msg) {
      text(error, msg);
      input.setAttribute('aria-invalid', 'true');
      input.setAttribute('aria-describedby', `${id}-err`);
      input.focus();
    } else {
      input.value = '';
      input.removeAttribute('aria-invalid');
    }
  };
  input.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      submit();
    }
  });
  const el = h('div', { class: 'typed' },
    h('label', { for: id, class: 'label', text: label }),
    h('div', { class: 'typed-row' }, input, h('button', { type: 'button', class: 'btn', onclick: submit, text: button })),
    error);
  return { el, input };
}

// PathPicker is a list of files and folders to send or upload.
export class PathPicker {
  constructor({ dialogs, filesPurpose, folderPurpose, listLabel, onChange }) {
    this.entries = [];
    this.onChange = onChange || (() => {});
    this.list = h('ul', { class: 'picklist', 'aria-label': listLabel });
    this.empty = h('p', { class: 'picklist-empty', text: 'Nothing added yet.' });

    this.wait = waitNote();
    this.addFiles = h('button', { type: 'button', class: 'btn', text: 'Add files…', onclick: () => this.choose(filesPurpose, this.addFiles) });
    this.addFolder = h('button', { type: 'button', class: 'btn', text: 'Add folder…', onclick: () => this.choose(folderPurpose, this.addFolder) });
    this.buttons = h('div', { class: 'btn-row' }, this.addFiles, this.addFolder);
    this.typed = typedPath({ label: 'Full path of a file or folder', placeholder: fmt.underHome('Documents', 'report.pdf'), button: 'Add', onAdd: (p) => this.addTyped(p) });
    this.noDialog = h('p', { class: 'note', hidden: true, text: 'This computer has no file dialog catdrop can use, so type or paste the full path instead.' });

    this.el = h('div', { class: 'picker' }, this.list, this.empty, this.buttons, this.wait.el, this.noDialog, this.typed.el);
    this.setDialogs(dialogs);
    this.render();
  }

  setDialogs(on) {
    this.buttons.hidden = !on;
    this.typed.el.hidden = on;
  }

  async choose(purpose, button) {
    const label = button.textContent;
    this.addFiles.disabled = this.addFolder.disabled = true;
    text(button, 'Choosing…');
    this.wait.start();
    try {
      const got = await askDialog(purpose);
      if (got === null) {
        this.setDialogs(false);
        this.noDialog.hidden = false;
        this.typed.input.focus();
        return;
      }
      this.add(got);
    } catch (e) {
      this.setDialogs(false);
      this.noDialog.hidden = false;
      text(this.noDialog, `${e.message} Type or paste the full path instead.`);
    } finally {
      this.wait.stop();
      text(button, label);
      this.addFiles.disabled = this.addFolder.disabled = false;
      if (!this.buttons.hidden) button.focus();
    }
  }

  async addTyped(p) {
    let res;
    try {
      res = await post('/api/stat', { paths: [p] });
    } catch (e) {
      return e.message;
    }
    const e = (res.entries || [])[0];
    if (!e) return 'catdrop could not look at that path.';
    if (e.error) return `${fmt.tilde(e.path)}: ${e.error}.`;
    this.add([e]);
    return '';
  }

  add(entries) {
    for (const e of entries) {
      if (e.error || this.entries.some((x) => x.path === e.path)) continue;
      this.entries.push(e);
    }
    this.render();
    this.onChange();
  }

  remove(path) {
    const i = this.entries.findIndex((e) => e.path === path);
    if (i < 0) return;
    this.entries.splice(i, 1);
    this.render();
    this.onChange();
    const rows = this.list.querySelectorAll('button');
    (rows[Math.min(i, rows.length - 1)] || this.addFiles).focus();
  }

  clear() {
    this.entries = [];
    this.render();
  }

  paths() { return this.entries.map((e) => e.path); }

  render() {
    replace(this.list, this.entries.map((e) => h('li', { class: 'pick' },
      h('span', { class: `pick-icon ${e.dir ? 'is-dir' : 'is-file'}`, 'aria-hidden': 'true' }),
      h('span', { class: 'pick-name', title: fmt.tilde(e.path), text: e.name }),
      h('span', { class: 'pick-meta', text: describe(e) }),
      h('button', { type: 'button', class: 'icon-btn', 'aria-label': `Remove ${e.name}`, title: 'Remove', onclick: () => this.remove(e.path) }, h('span', { 'aria-hidden': 'true', text: '×' })))));
    this.empty.hidden = this.entries.length > 0;
  }
}

// FolderField is one folder: where downloads go, or an inbox's files.
export class FolderField {
  constructor({ dialogs, purpose, value, onChange }) {
    this.purpose = purpose;
    this.onChange = onChange || (() => {});
    this.value = value || '';
    this.name = h('span', { class: 'folder-name' });
    this.path = h('span', { class: 'folder-path' });
    this.wait = waitNote();
    this.change = h('button', { type: 'button', class: 'btn', text: 'Change…', onclick: () => this.choose() });
    this.typed = typedPath({ label: 'Full path of a folder', placeholder: fmt.underHome('Downloads'), button: 'Use this folder', onAdd: (p) => this.setTyped(p) });
    this.noDialog = h('p', { class: 'note', hidden: true, text: 'This computer has no folder dialog catdrop can use, so type or paste the full path instead.' });
    this.el = h('div', { class: 'folder-field' },
      h('div', { class: 'folder-row' }, h('span', { class: 'folder-icon', 'aria-hidden': 'true' }), h('span', { class: 'folder-text' }, this.name, this.path), this.change),
      this.wait.el, this.noDialog, this.typed.el);
    this.setDialogs(dialogs);
    this.set(this.value, false);
  }

  setDialogs(on) {
    this.change.hidden = !on;
    this.typed.el.hidden = on;
  }

  set(p, notify = true) {
    this.value = p || '';
    text(this.name, p ? fmt.folderName(p) : 'No folder chosen');
    text(this.path, p ? fmt.shortPath(p) : '');
    if (notify) this.onChange(this.value);
  }

  async choose() {
    this.change.disabled = true;
    this.wait.start();
    try {
      const got = await askDialog(this.purpose);
      if (got === null) {
        this.setDialogs(false);
        this.noDialog.hidden = false;
        this.typed.input.value = this.value;
        this.typed.input.focus();
        return;
      }
      if (got.length) this.set(got[0].path);
    } catch (e) {
      this.setDialogs(false);
      this.noDialog.hidden = false;
      text(this.noDialog, `${e.message} Type or paste the full path instead.`);
    } finally {
      this.wait.stop();
      this.change.disabled = false;
      if (!this.change.hidden) this.change.focus();
    }
  }

  async setTyped(p) {
    let res;
    try {
      res = await post('/api/stat', { paths: [p] });
    } catch (e) {
      return e.message;
    }
    const e = (res.entries || [])[0];
    if (!e) return 'catdrop could not look at that path.';
    if (e.error === 'nothing is there') {
      // A folder that does not exist yet is created when it is used.
      this.set(e.path);
      return '';
    }
    if (e.error) return `${fmt.tilde(e.path)}: ${e.error}.`;
    if (!e.dir) return `${fmt.tilde(e.path)} is a file, not a folder.`;
    this.set(e.path);
    return '';
  }
}
