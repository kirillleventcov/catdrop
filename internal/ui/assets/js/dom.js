// Building the page. Every string goes in as text, never as markup: file
// names, the sender's description and error text are chosen by whoever is on
// the other end, so nothing here ever parses a string as HTML.

const forbidden = new Set(['innerHTML', 'outerHTML', 'style', 'srcdoc', 'href', 'src', 'action', 'formaction']);

// h makes an element. props sets attributes, with a few special keys:
// class, text, on<event>, and dataset. Children are nodes or strings.
export function h(tag, props, ...children) {
  const el = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v == null || v === false) continue;
      if (forbidden.has(k)) throw new Error(`h: ${k} is not set this way`);
      if (k === 'class') el.className = v;
      else if (k === 'text') el.textContent = String(v);
      else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k === 'value' || k === 'checked' || k === 'disabled' || k === 'selected' || k === 'hidden') el[k] = v;
      else el.setAttribute(k, v === true ? '' : String(v));
    }
  }
  add(el, children);
  return el;
}

function add(el, children) {
  for (const c of children.flat(Infinity)) {
    if (c == null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
}

// svg makes an SVG element, for the few things drawn rather than written.
export function svg(tag, attrs, ...children) {
  const el = document.createElementNS('http://www.w3.org/2000/svg', tag);
  for (const [k, v] of Object.entries(attrs || {})) el.setAttribute(k, String(v));
  add(el, children);
  return el;
}

// replace swaps an element's children for new ones.
export function replace(el, ...children) {
  el.replaceChildren();
  add(el, children);
  return el;
}

// text sets an element's text, touching the page only when it changed.
export function text(el, s) {
  s = s == null ? '' : String(s);
  if (el.textContent !== s) el.textContent = s;
}

// attr sets or removes an attribute, only when it changed.
export function attr(el, name, v) {
  if (v == null || v === false) {
    if (el.hasAttribute(name)) el.removeAttribute(name);
    return;
  }
  const s = v === true ? '' : String(v);
  if (el.getAttribute(name) !== s) el.setAttribute(name, s);
}

export function toggle(el, cls, on) {
  el.classList.toggle(cls, !!on);
}

// progressBar returns a bar and a function to move it. The fraction goes into
// a CSS property, which a Content-Security-Policy without inline styles
// allows, being set through the object model.
export function progressBar(label) {
  const fill = h('span', { class: 'bar-fill' });
  const bar = h('span', { class: 'bar', role: 'progressbar', 'aria-label': label, 'aria-valuemin': 0, 'aria-valuemax': 100 }, fill);
  let last = -1;
  const set = (fraction, valueText) => {
    const f = Math.max(0, Math.min(1, Number.isFinite(fraction) ? fraction : 0));
    const pct = Math.floor(f * 100);
    if (f !== last) {
      bar.style.setProperty('--p', String(f));
      last = f;
    }
    attr(bar, 'aria-valuenow', pct);
    attr(bar, 'aria-valuetext', valueText || `${pct}%`);
  };
  set(0);
  return { el: bar, set, label: (s) => attr(bar, 'aria-label', s) };
}

// keyed keeps a section whose contents are rebuilt only when its key changes,
// so that buttons the person may be focused on survive every progress update.
export function keyed(el) {
  let key;
  let update = null;
  return {
    el,
    // show rebuilds the section with build() if key is new, then calls the
    // update function build returned, if any.
    show(k, build, ...args) {
      if (k !== key) {
        const hadFocus = el.contains(document.activeElement);
        key = k;
        el.replaceChildren();
        update = build(el) || null;
        if (hadFocus) {
          const next = el.querySelector('[data-autofocus]') || el.closest('[tabindex="-1"]');
          if (next) next.focus({ preventScroll: true });
        }
      }
      if (update) update(...args);
    },
  };
}
