// Shared UI pieces. When to use which: docs/design/dashboard.md.
import { h, icon, btn, copy, num } from './dom.js';
import { errText } from './api.js';

// ---------------- toasts ----------------
let toastHost;
export function toast(msg, kind = '') {
  if (!toastHost) { toastHost = h('div.toasts', { role: 'status', 'aria-live': 'polite' }); document.body.append(toastHost); }
  const el = h('div.toast', { class: kind },
    icon(kind === 'err' ? 'alert' : 'check'), h('div', msg),
    h('button.x', { 'aria-label': 'Dismiss', onclick: () => el.remove() }, icon('x', 'sm')));
  toastHost.append(el);
  setTimeout(() => el.remove(), kind === 'err' ? 8000 : 3500);
}
export const toastErr = (e) => toast(errText(e), 'err');

// ---------------- dialogs ----------------
// modal({title, desc, body, actions: [{label, kind, submit, onClick(close, form)}], wide, submit, onClose})
// onClick may be async; the dialog closes unless it returns false, and shows what it throws.
export function modal({ title, desc, body, actions = [], wide = false, keep = false, onClose, submit }) {
  const dlg = h('dialog.dlg', { class: wide ? 'wide' : '', 'aria-labelledby': 'dlg-t' });
  const form = h('form', { method: 'dialog', style: { display: 'contents' }, novalidate: true });
  const close = (v) => { if (dlg.open) dlg.close(v); };
  const err = h('div.notice.err', { hidden: true, role: 'alert' });
  const footBtns = actions.map((a) => {
    const b = btn(a.label, { kind: a.kind, type: a.submit ? 'submit' : 'button' });
    if (!a.submit) b.addEventListener('click', () => run(a, b));
    return b;
  });
  async function run(a, b) {
    err.hidden = true;
    if (!a.onClick) return close();
    b.disabled = true;
    const spin = a.busy !== false ? h('span.spinner') : null;
    if (spin) b.prepend(spin);
    try { const r = await a.onClick(close, form); if (r !== false) close(); }
    catch (e) { err.replaceChildren(icon('alert'), h('div', errText(e))); err.hidden = false; }
    finally { spin?.remove(); b.disabled = false; }
  }
  form.addEventListener('submit', (e) => {
    e.preventDefault();
    const i = actions.findIndex((a) => a.submit);
    if (i >= 0) run(actions[i], footBtns[i]);
  });
  form.append(
    h('div.dlg-head', h('div', h('h2#dlg-t', title), desc ? h('p', desc) : null),
      btn('', { kind: 'ghost', ico: 'x', title: 'Close', onClick: () => close() })),
    h('div.dlg-body', err, body),
    actions.length ? h('div.dlg-foot', footBtns) : null,
  );
  dlg.append(form);
  dlg.addEventListener('close', () => { onClose?.(dlg.returnValue); dlg.remove(); });
  // A click beside the dialog closes it, unless that would lose something: typed text, or a secret shown once (keep).
  form.addEventListener('input', () => { keep = true; });
  dlg.addEventListener('click', (e) => { if (e.target === dlg && !keep) close(); });
  document.body.append(dlg);
  dlg.showModal();
  // Start in the first field of a form, else on the last button, never on the close button.
  (submit && form.querySelector('.dlg-body :is(input,textarea,select)') || footBtns.at(-1))?.focus();
  return { dlg, form, close };
}

export function confirmDialog({ title, desc, confirm = 'Confirm', danger = false, typeToConfirm, body }) {
  return new Promise((resolve) => {
    let ok = false;
    const input = typeToConfirm ? h('input.input.mono', { autocomplete: 'off', 'aria-label': `Type ${typeToConfirm} to confirm` }) : null;
    const m = modal({
      title, desc,
      body: h('div.stack', body, input ? h('div.field', h('label', 'Type ', h('code', typeToConfirm), ' to confirm'), input) : null),
      actions: [
        { label: 'Cancel', onClick: () => true },
        { label: confirm, kind: danger ? 'danger solid' : 'primary', submit: true, busy: false, onClick: () => {
          if (input && input.value.trim() !== typeToConfirm) { input.setAttribute('aria-invalid', 'true'); input.focus(); return false; }
          ok = true; return true;
        } },
      ],
      onClose: () => resolve(ok),
    });
    (input || m.form.querySelector('.btn.primary,.btn.solid'))?.focus();
  });
}

// Show a secret once, with a copy button.
export function secretDialog({ title, desc, secret, extra }) {
  modal({
    title, desc, keep: true,
    body: h('div.stack', h('div.notice.warn', icon('lock'), h('div', 'Copy it now. It will not be shown again.')), copyable(secret, { secret: true }), extra),
    actions: [{ label: 'Done', kind: 'primary', onClick: () => true }],
  });
}

// The name in a table's first column when it opens a dialog, not a page.
export const nameButton = (label, onClick) => h('button.link.primary-cell', { type: 'button', style: { textAlign: 'left' }, onclick: onClick }, label);

// ---------------- menus ----------------
// openMenu(anchor, [{label, onClick, href, danger, disabled, title, checked} | '-' | {header}]). Text only.
export function openMenu(anchor, items) {
  document.querySelector('.menu')?._close?.();
  const el = h('div.menu', { role: 'menu' });
  for (const it of items) {
    if (!it) continue;
    if (it === '-') { if (el.lastChild && el.lastChild.tagName !== 'HR') el.append(h('hr')); continue; }
    if (it.header) { el.append(h('div.label', it.header)); continue; }
    el.append(h(it.href ? 'a' : 'button', { role: it.checked == null ? 'menuitem' : 'menuitemradio', 'aria-checked': it.checked == null ? null : String(it.checked),
      href: it.href, class: it.danger ? 'danger' : '', disabled: it.disabled, title: it.title, type: it.href ? null : 'button',
      onclick: (e) => { close(); it.onClick?.(e); } }, h('span', it.label), it.checked ? icon('check', 'sm check') : null));
  }
  if (el.lastChild?.tagName === 'HR') el.lastChild.remove();
  document.body.append(el);
  const r = anchor.getBoundingClientRect(), mw = el.offsetWidth, mh = el.offsetHeight;
  let left = Math.min(r.right - mw, innerWidth - mw - 8); if (left < 8) left = Math.min(r.left, innerWidth - mw - 8);
  let top = r.bottom + 4; if (top + mh > innerHeight - 8) top = Math.max(8, r.top - mh - 4);
  Object.assign(el.style, { left: `${Math.max(8, left)}px`, top: `${top}px` });
  anchor.setAttribute('aria-expanded', 'true');
  const items$ = [...el.querySelectorAll('[role^=menuitem]:not([disabled])')];
  items$[0]?.focus();
  function onKey(e) {
    const i = items$.indexOf(document.activeElement);
    if (e.key === 'Escape') { e.preventDefault(); close(); anchor.focus(); }
    else if (e.key === 'ArrowDown') { e.preventDefault(); items$[(i + 1) % items$.length]?.focus(); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); items$[(i - 1 + items$.length) % items$.length]?.focus(); }
    else if (e.key === 'Tab') close();
  }
  function onDown(e) { if (!el.contains(e.target) && !anchor.contains(e.target)) close(); }
  function close() {
    el.remove(); anchor.setAttribute('aria-expanded', 'false');
    document.removeEventListener('keydown', onKey, true); document.removeEventListener('pointerdown', onDown, true);
    removeEventListener('resize', close);
  }
  el._close = close;
  document.addEventListener('keydown', onKey, true);
  document.addEventListener('pointerdown', onDown, true);
  addEventListener('resize', close);
}
// A button that opens a menu. Without a label it is the "more" button of a row or a page head.
export function menuButton(items, { label = '', title = 'More actions', ico = 'more', size, kind = label ? '' : 'ghost' } = {}) {
  const b = btn(label, { kind, ico, title, size, attrs: { 'aria-haspopup': 'menu', 'aria-expanded': 'false' } });
  b.addEventListener('click', (e) => { e.stopPropagation(); openMenu(b, typeof items === 'function' ? items() : items); });
  return b;
}

// ---------------- status ----------------
// status(kind, text): a dot and a word. kind: '' neutral, 'ok' live, 'busy' changing, 'warn', 'err', 'off' stopped or absent.
export const status = (kind, text, title) => h('span.chip', { class: kind, title }, text);
const STATE = {
  init: ['busy', 'starting'], provisioning: ['busy', 'starting'], provisioned: ['busy', 'starting'], cloning: ['busy', 'copying'],
  ready: ['ok', 'ready'], idle: ['ok', 'idle'], running: ['ok', 'working'], archiving: ['busy', 'stopping'],
  archived: ['off', 'stopped'], stopped: ['off', 'stopped'], cancelled: ['off', 'cancelled'], error: ['err', 'error'], failed: ['err', 'failed'],
  saving: ['busy', 'saving'], pending: ['busy', 'pending'], queued: ['busy', 'queued'], completed: ['ok', 'completed'], done: ['ok', 'done'],
  finished: ['ok', 'finished'], active: ['ok', 'active'], online: ['ok', 'online'], offline: ['off', 'offline'], revoked: ['off', 'revoked'],
  expired: ['err', 'expired'], interrupted: ['warn', 'interrupted'], degraded: ['warn', 'degraded'],
};
// The status of an API state name (sandbox, snapshot, command, key).
export function stateChip(state, label) {
  const [kind, text] = STATE[state] || ['', state || 'unknown'];
  return status(kind, label || text, state);
}
export const isLive = (s) => ['ready', 'idle', 'running'].includes(s);
export const isBusy = (s) => ['init', 'provisioning', 'provisioned', 'cloning', 'archiving'].includes(s);
export const isStopped = (s) => s === 'archived' || s === 'stopped';

// "12 / 24 GiB" over a thin bar. The bar is grey and turns amber from 90 %.
const bar = (pct, warn) => h('div.bar', { class: warn && pct >= 90 ? 'warn' : '' }, h('span', { style: { width: `${Math.min(100, pct || 0)}%` } }));
export function usage(used, total, unit = '', label, warn = false) {
  return h('div.use', { role: 'meter', 'aria-label': label, 'aria-valuemin': 0, 'aria-valuemax': total || 0, 'aria-valuenow': used || 0 },
    h('div', num(used || 0), h('span', ` / ${num(total || 0)}${unit && ` ${unit}`}`)), bar(total > 0 ? (used / total) * 100 : 0, warn));
}
// stats([{label, value, of, pct, warn, hint}]): the few numbers that sum a page up. pct adds a bar.
export const stats = (items) => h('div.stats', items.filter(Boolean).map((s) => h('div.stat',
  h('span.k', s.label), h('span.v', s.value, s.of != null ? h('small', ` / ${s.of}`) : null),
  s.pct != null ? bar(s.pct, s.warn) : null, s.hint ? h('span.d', s.hint) : null)));

export function copyable(text, { secret = false, label = 'Copy' } = {}) {
  const b = btn('', { kind: 'ghost', size: 'sm', ico: 'copy', title: label });
  b.addEventListener('click', async () => {
    if (await copy(text)) { b.replaceChildren(icon('check')); setTimeout(() => b.replaceChildren(icon('copy')), 1400); }
  });
  return h('div.copyable', { class: secret ? 'secret' : '' }, h('code', text), b);
}
export function copyBtn(text, title = 'Copy') {
  const b = btn('', { kind: 'ghost', size: 'sm', ico: 'copy', title });
  b.addEventListener('click', async (e) => { e.stopPropagation(); if (await copy(text)) toast('Copied'); });
  return b;
}
export const idText = (id) => h('span.row', { style: { gap: '2px' } }, h('code.idlink', id), copyBtn(id, 'Copy id'));

// ---------------- page layout ----------------
// pageHead({title, crumbs: [{label, href}], meta: [..], actions}). meta is one quiet line of facts under the title.
export function pageHead({ title, meta, actions, crumbs }) {
  return h('header.page-head',
    h('div.grow',
      crumbs ? h('nav.crumbs', { 'aria-label': 'Breadcrumb' }, crumbs.flatMap((c, i) => [i ? '/' : null, c.href ? h('a', { href: c.href }, c.label) : h('span', c.label)])) : null,
      h('h1', title), meta ? h('div.meta', meta.filter(Boolean).map((m) => h('span', m))) : null),
    actions ? h('div.actions', actions) : null);
}
// section({title, count, actions, hint, body}): a titled part of a page. No box.
export function section({ title, count, actions, hint, body }) {
  return h('section.sec',
    h('div.sec-head', h('h2', title, count != null ? h('small', count) : null), actions),
    hint ? h('p.sec-hint', hint) : null, body);
}
// facts([[label, value], …]): label and value pairs. Pairs without a value are left out.
export const facts = (rows) => h('dl.kv', rows.filter((r) => r && r[1] != null && r[1] !== false).flatMap(([k, v]) => [h('dt', k), h('dd', v)]));
// A box. Only for a tool with its own inside: a terminal, a file browser, a chart.
export function card({ title, sub, actions, body, foot, flush = false, cls = '' }) {
  return h('section.card', { class: cls },
    title ? h('div.card-head', h('div', h('h2', title), sub ? h('div.sub', sub) : null), actions ? h('div.row', actions) : null) : null,
    flush ? body : h('div.card-body', body),
    foot ? h('div.card-foot', foot) : null);
}
export const empty = ({ title, text, action }) => h('div.empty', h('h3', title), text ? h('p', text) : null, action);
export const loading = (text = 'Loading…') => h('div.loading', h('span.spinner'), text);
export function errorBox(e, retry) {
  return h('div.notice.err', { role: 'alert' }, icon('alert'), h('div.grow', errText(e)), retry ? btn('Retry', { size: 'sm', onClick: retry }) : null);
}

// table({cols: [{label, name, cls, render(row)}], rows, onRow(row), rowLabel(row), emptyEl})
// The first column is the name of the row. When the page is too narrow for the columns, a row shows its name and under it
// the other cells with their labels (name: '' hides a label, cls 'wrap' lets a cell wrap and gives it a line of its own).
export function table({ cols, rows, onRow, emptyEl, rowLabel }) {
  if (!rows.length && emptyEl) return emptyEl;
  const name = (c) => c.name ?? (typeof c.label === 'string' ? c.label : null);
  return h('div.table-wrap', h('table.t.rows',
    h('thead', h('tr', cols.map((c) => h('th', { class: c.cls, scope: 'col' }, c.label)))),
    h('tbody', rows.map((r) => {
      const tr = h('tr', { class: onRow ? 'clickable' : '' }, cols.map((c) => h('td', { class: c.cls, 'data-label': name(c) }, c.render(r))));
      if (onRow) tr.addEventListener('click', (e) => { if (!e.target.closest('a,button,input,select,label')) onRow(r, e); });
      if (rowLabel) tr.setAttribute('aria-label', rowLabel(r));
      return tr;
    }))));
}
// The filter field of a list. "/" focuses it.
export function searchBox(label, onInput) {
  const input = h('input.input', { type: 'search', placeholder: label, 'aria-label': label, 'data-search': '' });
  input.addEventListener('input', () => onInput(input.value.trim().toLowerCase()));
  return h('div.search', icon('search'), input);
}

export function field(label, control, hint, { full = false, id } = {}) {
  id = id || control.id || `f-${Math.random().toString(36).slice(2, 8)}`;
  const target = control.matches?.('input,select,textarea') ? control : control.querySelector?.('input,select,textarea');
  if (target && !target.id) target.id = id;
  return h('div.field', { class: full ? 'full' : '' },
    h('label', { for: target?.id || id }, label), control, hint ? h('div.hint', hint) : null);
}
export function checkbox(name, title, desc, checked = false) {
  return h('label.check', h('input', { type: 'checkbox', name, checked }), h('div', h('div.t', title), desc ? h('div.d', desc) : null));
}

// One choice of a few: segmented([[value, label, count?], …], value, onChange, ariaLabel). The element has .value.
export function segmented(options, value, onChange, label) {
  const el = h('div.seg', { role: 'radiogroup', 'aria-label': label });
  const draw = () => el.replaceChildren(...options.map(([v, l, n]) => h('button', {
    type: 'button', role: 'radio', 'aria-checked': String(v === value), tabindex: v === value ? '0' : '-1',
    onclick: () => { value = v; draw(); onChange?.(v); },
  }, l, n != null ? h('small', n) : null)));
  el.addEventListener('keydown', (e) => {
    const i = options.findIndex(([v]) => v === value);
    const d = e.key === 'ArrowRight' || e.key === 'ArrowDown' ? 1 : e.key === 'ArrowLeft' || e.key === 'ArrowUp' ? -1 : 0;
    if (!d) return;
    e.preventDefault(); value = options[(i + d + options.length) % options.length][0]; draw(); onChange?.(value);
    el.querySelector('[aria-checked=true]')?.focus();
  });
  draw();
  Object.defineProperty(el, 'value', { get: () => value });
  return el;
}

// Sub-pages of one thing: tabs([[key, label], …], current, base). Each tab is a link to base/key.
export function tabs(items, current, base) {
  const el = h('nav.tabs', { 'aria-label': 'Sections' }, items.map(([key, label]) =>
    h('a', { href: key ? `${base}/${key}` : base, 'aria-current': key === current ? 'page' : null }, label)));
  // On a phone the row scrolls: bring the current tab into view.
  requestAnimationFrame(() => { const a = el.querySelector('[aria-current]'); if (a) el.scrollLeft = a.offsetLeft - (el.clientWidth - a.offsetWidth) / 2; });
  return el;
}

// ---------------- brand ----------------
const LOGO = () => {
  const t = document.createElement('template');
  t.innerHTML = '<svg class="logo" viewBox="0 0 32 32" aria-hidden="true"><rect width="32" height="32" rx="8" fill="var(--accent)"/><rect x="7" y="7" width="8" height="8" rx="2" fill="var(--accent-fg)"/><rect x="17" y="7" width="8" height="8" rx="2" fill="var(--accent-fg)" fill-opacity=".55"/><rect x="7" y="17" width="8" height="8" rx="2" fill="var(--accent-fg)" fill-opacity=".55"/><rect x="17.75" y="17.75" width="6.5" height="6.5" rx="1.5" fill="none" stroke="var(--accent-fg)" stroke-width="1.5"/></svg>';
  return t.content.firstChild;
};
export const brand = (href = '/') => h('a.brand', { href }, LOGO(), 'CrowdVM');
