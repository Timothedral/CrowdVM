// App shell: session, routing, sidebar, keyboard shortcuts.
import { h, icon, btn, initials, num, plural } from './dom.js';
import { api, auth, setUnauthorizedHandler, setOrgScope } from './api.js';
import { openMenu, modal, toastErr, toast, brand, empty, errorBox } from './ui.js';

// [path, label, key after "g"]. MAIN is the sidebar. SETTINGS replaces it on a settings page; a gap divides its groups.
const MAIN = [['/sandboxes', 'Sandboxes', 's'], ['/stats', 'Statistics', 'd'], ['/snapshots', 'Snapshots', 'p'], ['/nodes', 'Nodes', 'n'], ['/environments', 'Environments', 'e'], ['/credits', 'Credits', 'c']];
const SETTINGS = [
  [['/account', 'Account', 'u'], ['/org', 'Organization', 'o']],
  [['/ai', 'AI credentials', 'a'], ['/keys', 'API keys', 'k']],
  [['/webhooks', 'Webhooks', 'w'], ['/ci', 'CI runners', 'i'], ['/telemetry', 'Telemetry', 't'], ['/api-explorer', 'API explorer', 'r']],
];
const ADMIN = [['/admin', 'Admin', 'x']];
const settings = () => [...SETTINGS, session.me?.isAdmin ? ADMIN : []];
const allNav = () => [...MAIN, ...settings().flat()];
const at = (href) => location.pathname === href || location.pathname.startsWith(href + '/');

// [pattern, module, {public, bare}]
const ROUTES = [
  [/^\/login$/, 'auth', { public: true, bare: true }],
  [/^\/signup$/, 'auth', { public: true, bare: true }],
  [/^\/device$/, 'device', { bare: true }],
  [/^\/invite$/, 'invite', { bare: true }],
  [/^\/desktop\/(?<id>[\w-]+)$/, 'desktop', { public: true, bare: true }],
  [/^\/sandboxes$/, 'sandboxes'],
  [/^\/sandboxes\/(?<id>[\w-]+)(?:\/(?<tab>[\w-]+))?$/, 'sandbox'],
  [/^\/stats$/, 'stats'],
  [/^\/snapshots$/, 'snapshots'],
  [/^\/nodes(?:\/(?<id>[^/]+))?$/, 'nodes'],
  [/^\/environments$/, 'environments'],
  [/^\/environments\/(?<id>[^/]+)$/, 'environment'],
  [/^\/ai$/, 'ai'],
  [/^\/keys$/, 'keys'],
  [/^\/webhooks$/, 'webhooks'],
  [/^\/telemetry$/, 'telemetry'],
  [/^\/ci$/, 'ci'],
  [/^\/api-explorer$/, 'explorer'],
  [/^\/org$/, 'org'],
  [/^\/credits$/, 'credits'],
  [/^\/account$/, 'account'],
  [/^\/admin$/, 'admin'],
];

// active = the account's active wallet (what the CLI and API keys bill).
// view = the organization the dashboard shows and creates in; kept in this browser only.
export const session = { me: null, orgs: [], active: null, view: null, credits: null, notices: [] };
const VIEW_KEY = 'crowdvm.view';
const root = document.getElementById('root');
let shell = null, current = null;

export function nav(path, { replace = false } = {}) {
  if (path === location.pathname + location.search) return render();
  history[replace ? 'replaceState' : 'pushState'](null, '', path);
  render();
}

setUnauthorizedHandler(() => {
  session.me = null;
  if (!location.pathname.match(/^\/(login|signup|desktop)/)) {
    nav(`/login?next=${encodeURIComponent(location.pathname + location.search)}`, { replace: true });
  }
});

async function loadSession() {
  try {
    const r = await auth.me();
    session.me = r.user || r;
  } catch { session.me = null; }
}

export async function refreshShell() {
  if (!session.me) return;
  const [orgs, credits, me, notices] = await Promise.allSettled([api.get('/orgs'), api.get('/credits'), auth.me(), api.get('/notices')]);
  session.notices = notices.status === 'fulfilled' ? notices.value.notices || [] : [];
  if (me.status === 'fulfilled' && (me.value.user || me.value).id) session.me = me.value.user || me.value;
  if (orgs.status === 'fulfilled') {
    session.orgs = orgs.value.orgs || [];
    session.active = session.orgs.find((o) => o.active) || session.orgs[0] || null;
    let stored = null;
    try { stored = localStorage.getItem(VIEW_KEY); } catch { /* private mode */ }
    applyView(session.orgs.find((o) => o.id === stored) || session.active);
  }
  session.credits = credits.status === 'fulfilled' ? credits.value : null;
  if (shell) drawSidebar();
}

function applyView(o) {
  session.view = o || null;
  setOrgScope(!o ? null : o.type === 'personal' ? 'personal' : o.id);
}

// Change what the dashboard views. Never touches the active wallet.
export function setView(id) {
  const o = session.orgs.find((x) => x.id === id);
  if (!o) return;
  try { localStorage.setItem(VIEW_KEY, o.id); } catch { /* private mode */ }
  applyView(o);
  render();
}

const orgLabel = (o) => (o.type === 'personal' ? `${o.name} (personal)` : o.name);
// The only control that sets the active wallet: what the CLI and API keys bill when a request names no organization.
async function setWallet(o) {
  if (o.active) return;
  try { await api.patch('/orgs/active', { org: o.type === 'personal' ? null : o.id }); await refreshShell(); toast(`The CLI and API keys now bill ${orgLabel(o)}`); }
  catch (e) { toastErr(e); }
}

// ---------------- theme ----------------
export function getTheme() { try { return localStorage.getItem('crowdvm.theme') || 'system'; } catch { return 'system'; } }
export function setTheme(t) {
  try { t === 'system' ? localStorage.removeItem('crowdvm.theme') : localStorage.setItem('crowdvm.theme', t); } catch { /* private mode */ }
  if (t === 'system') delete document.documentElement.dataset.theme; else document.documentElement.dataset.theme = t;
}

// ---------------- shell ----------------
function buildShell() {
  const sidebar = h('aside.sidebar', { id: 'sidebar', 'aria-label': 'Main navigation' });
  const main = h('main.main', { id: 'main', tabindex: '-1' });
  const topbar = h('div.topbar',
    btn('', { kind: 'ghost', ico: 'menu', title: 'Open navigation', onClick: () => toggleNav(true), attrs: { 'aria-controls': 'sidebar' } }),
    brand('/sandboxes'));
  const notices = h('div.shell-notices', { role: 'status', 'aria-live': 'polite' });
  const app = h('div.app', h('a.skip-link', { href: '#main' }, 'Skip to content'), sidebar, h('div.main', topbar, notices, main));
  root.replaceChildren(app);
  shell = { app, sidebar, main, notices, counts: {}, back: '/sandboxes' };
  drawSidebar();
}

function toggleNav(open) {
  if (!shell) return;
  shell.app.classList.toggle('nav-open', open);
  shell.app.querySelector('.scrim')?.remove();
  if (open) {
    shell.app.append(h('div.scrim', { onclick: () => toggleNav(false) }));
    shell.sidebar.querySelector('a[aria-current=page], a')?.focus();
  }
}

// Account-wide alerts above every page: a closed account, server notices, credits running out.
function drawNotices() {
  const me = session.me || {}, w = session.credits?.wallet || session.credits || {};
  const bal = w.balanceCredits ?? w.balance, enforced = w.enforced ?? session.credits?.enforced;
  const out = [];
  if (me.closed && location.pathname !== '/account') { // that page says it itself
    out.push(h('div.notice.err', icon('alert'), h('div', h('b', 'This account is closed. '), 'Sandboxes are stopped and changes are refused.',
      me.purgeAt ? ` Its data is deleted on ${new Date(me.purgeAt).toLocaleDateString()}. ` : ' ', h('a', { href: '/account' }, 'Reopen it'))));
  }
  const text = (n) => [n.message, n.sandboxId ? [' ', h('a', { href: `/sandboxes/${n.sandboxId}` }, 'Open sandbox')] : null];
  const groups = new Map(); // notices that say the same are one
  for (const n of session.notices) {
    const key = `${n.kind} ${n.title}`;
    groups.set(key, [...(groups.get(key) || []), n]);
  }
  const open = [...shell.notices.querySelectorAll('details[open]')].map((d) => d.dataset.key);
  const shown = [...groups].slice(0, 3);
  for (const [key, ns] of shown) {
    const n = ns[0], lv = { error: 'err', warning: 'warn' }[n.level];
    out.push(h('div.notice', { class: lv || '' }, icon(lv ? 'alert' : 'info'),
      ns.length > 1
        ? h('details.more.grow', { 'data-key': key, open: open.includes(key) }, h('summary', icon('chevron', 'sm'), `${n.title || n.kind} (${ns.length})`), h('div.stack', ns.map((x) => h('div', text(x)))))
        : h('div.grow', n.title ? h('b', n.title, '. ') : null, text(n)),
      btn('', { kind: 'ghost', size: 'sm', ico: 'x', title: ns.length > 1 ? `Dismiss these ${ns.length}` : 'Dismiss', onClick: () => dismiss(ns.map((x) => x.id)) })));
  }
  const rest = session.notices.length - shown.reduce((sum, [, ns]) => sum + ns.length, 0);
  if (rest) {
    out.push(h('div.row.end.small', h('span.muted', plural(rest, 'more notice')), btn('Dismiss all', { kind: 'ghost', size: 'sm', onClick: () => dismiss() })));
  }
  if (enforced && bal != null && bal < 2 && !session.notices.some((n) => /credit|grace|balance|billing/.test(n.kind))) {
    out.push(h('div.notice', { class: bal <= 0 ? 'err' : 'warn' }, icon('alert'), h('div',
      bal <= 0 ? 'You are out of credits: new sandboxes do not start and running ones are stopped. ' : `Credits are low (${num(bal, 1)} left, about ${num(bal, 1)} hours of a default sandbox). `,
      h('a', { href: '/credits' }, 'Credits'))));
  }
  shell.notices.replaceChildren(...out);
}

async function dismiss(ids) {
  try {
    if (ids) await Promise.all(ids.map((id) => api.post(`/notices/${encodeURIComponent(id)}/dismiss`, {})));
    else await api.post('/notices/dismiss-all', {});
    session.notices = ids ? session.notices.filter((n) => !ids.includes(n.id)) : [];
    drawNotices();
  } catch (e) { toastErr(e); refreshShell(); }
}

function drawSidebar() {
  drawNotices();
  const inSettings = settings().flat().some(([href]) => at(href));
  if (!inSettings) shell.back = location.pathname + location.search;
  const c = session.credits, balance = c?.balance ?? c?.wallet?.balanceCredits;
  const right = { '/credits': balance != null ? num(balance, 1) : '', ...shell.counts };
  const link = ([href, label]) => h('a', { href, 'aria-current': at(href) ? 'page' : null, onclick: () => toggleNav(false) },
    h('span.grow', label), right[href] ? h('span.count', right[href]) : null);
  const menuBtn = (kids, items, label) => {
    const b = h('button.nav-btn', { type: 'button', 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-label': label, onclick: () => openMenu(b, items()) }, kids, icon('down', 'sm'));
    return b;
  };
  // What the dashboard shows, and where the sandboxes and keys made here bill. The wallet of the CLI is set apart.
  const org = session.orgs.length > 1 ? menuBtn(h('span.grow', session.view ? orgLabel(session.view) : '—'), () => [
    { header: 'Show in the dashboard' },
    ...session.orgs.map((o) => ({ label: orgLabel(o), checked: o.id === session.view?.id, onClick: () => setView(o.id) })),
    '-', { header: 'CLI and API keys bill' },
    ...session.orgs.map((o) => ({ label: orgLabel(o), checked: !!o.active, onClick: () => setWallet(o) })),
  ], 'Organization') : null;
  const me = session.me || {}, name = me.displayName || me.login || me.username || 'You', theme = getTheme();
  const user = menuBtn([h('span.avatar', initials(name)), h('span.grow', name)], () => [
    { header: me.login || me.username || '' },
    { label: 'Account', onClick: () => nav('/account') },
    { label: 'Keyboard shortcuts', onClick: showShortcuts },
    '-', { header: 'Theme' },
    ...[['system', 'System'], ['light', 'Light'], ['dark', 'Dark']].map(([v, l]) => ({ label: l, checked: theme === v, onClick: () => setTheme(v) })),
    '-', { label: 'Sign out', onClick: logout },
  ], 'Account menu');
  shell.sidebar.replaceChildren(...[brand('/sandboxes'),
    inSettings
      ? h('nav.nav', { 'aria-label': 'Settings' }, h('a', { href: shell.back }, icon('back', 'sm'), h('span', 'Back')), h('div.nav-title', 'Settings'),
        settings().flatMap((g, i) => [i && g.length ? h('div.gap') : null, g.map(link)]))
      : [org ? h('div.nav.org', org) : null, h('nav.nav', MAIN.map(link))],
    h('div.nav.sidebar-foot', inSettings ? null : h('a', { href: '/settings', onclick: () => toggleNav(false) }, h('span', 'Settings')), user)].flat().filter(Boolean));
}

async function logout() {
  try { await auth.logout(); } catch { /* ignore */ }
  session.me = null; shell = null;
  nav('/login', { replace: true });
}

// A number at the right of a sidebar entry, set by its page (running sandboxes, nodes online).
export function setNavCount(href, n) {
  const text = n ? String(n) : '';
  if (shell && (shell.counts[href] || '') !== text) { shell.counts[href] = text; drawSidebar(); }
}

// ---------------- router ----------------
async function render() {
  const path = location.pathname.replace(/\/+$/, '') || '/';
  if (path === '/' && location.hash.startsWith('#/')) return nav(location.hash.slice(1), { replace: true }); // old /#/path links (e.g. in emails)
  if (path === '/') return nav(session.me ? '/sandboxes' : '/login', { replace: true });
  if (path === '/settings') return nav('/account', { replace: true });
  if (path === '/dashboard') {
    const q = new URLSearchParams(location.search), tab = q.get('tab');
    q.delete('tab');
    return nav(`/${tab && /^[\w-]+$/.test(tab) ? tab : 'sandboxes'}${q.size ? `?${q}` : ''}`, { replace: true });
  }
  let match = null, mod = null, opts = {};
  for (const [re, m, o = {}] of ROUTES) { const x = re.exec(path); if (x) { match = x; mod = m; opts = o; break; } }

  current?.abort();
  document.querySelector('.menu')?._close?.();
  const ctl = new AbortController();
  current = ctl;

  if (!opts.public && !session.me) {
    return nav(`/login?next=${encodeURIComponent(location.pathname + location.search)}`, { replace: true });
  }
  if (session.me && (path === '/login' || path === '/signup')) return nav(new URLSearchParams(location.search).get('next') || '/sandboxes', { replace: true });

  let host;
  if (opts.bare || !mod) {
    shell = null;
    host = h('div');
    root.replaceChildren(host);
  } else {
    // The first page waits for the org list: its requests must carry the viewed organization.
    if (!shell) { buildShell(); await refreshShell(); if (ctl.signal.aborted) return; }
    drawSidebar();
    drawNotices();
    host = h('div.content');
    shell.main.replaceChildren(host);
    toggleNav(false);
  }
  const ctx = {
    root: host, signal: ctl.signal, params: match?.groups || {}, query: new URLSearchParams(location.search), path,
    nav, session, refreshShell, setNavCount, setView,
    title: (t) => { document.title = t ? `${t} · CrowdVM` : 'CrowdVM'; },
    wide: (on = true) => host.classList.toggle('wide', on),
  };
  if (!mod) {
    ctx.title('Not found');
    host.className = 'content';
    host.append(empty({ title: 'Page not found', text: `There is no page at ${path}.`, action: h('a.btn', { href: '/sandboxes' }, 'Go to sandboxes') }));
    return;
  }
  try {
    const page = await import(`./pages/${mod}.js`);
    if (ctl.signal.aborted) return;
    await page.default(ctx);
    if (!opts.bare && shell && document.activeElement === document.body) shell.main.focus({ preventScroll: true });
  } catch (e) {
    if (e.name === 'AbortError' || ctl.signal.aborted) return;
    console.error(e);
    host.replaceChildren(errorBox(e));
  }
}

document.addEventListener('click', (e) => {
  const a = e.target.closest('a[href]');
  if (!a || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  if (a.target || a.hasAttribute('download') || a.dataset.native != null) return;
  const url = new URL(a.href, location.href);
  if (url.origin !== location.origin || url.pathname.startsWith('/api/') || url.pathname.startsWith('/auth/')) return;
  if (url.pathname === location.pathname && url.hash) return;
  e.preventDefault();
  nav(url.pathname + url.search);
});
addEventListener('popstate', render);

// ---------------- keyboard ----------------
let gPending = 0;
function typing(t) { return t.closest('input,textarea,select,[contenteditable=""],[contenteditable=true],.screen'); }
document.addEventListener('keydown', (e) => {
  if (e.metaKey || e.ctrlKey || e.altKey || typing(e.target) || document.querySelector('dialog[open]') || !shell) return;
  if (gPending && Date.now() - gPending < 1200) {
    gPending = 0;
    const item = allNav().find((i) => i[2] === e.key);
    if (item) { e.preventDefault(); nav(item[0]); }
    return;
  }
  if (e.key === 'g') { gPending = Date.now(); return; }
  if (e.key === '/') { const s = document.querySelector('[data-search]'); if (s) { e.preventDefault(); s.focus(); } }
  else if (e.key === '?') { e.preventDefault(); showShortcuts(); }
  else if (e.key === 'c') { const b = document.querySelector('[data-create]'); if (b) { e.preventDefault(); b.click(); } }
});

function showShortcuts() {
  const row = (keys, what) => h('tr', h('td', keys.map((k) => h('span.kbd', k)).reduce((a, k, i) => (i ? [...a, ' ', k] : [k]), [])), h('td', what));
  modal({
    title: 'Keyboard shortcuts',
    body: h('table.t', h('tbody',
      row(['c'], 'Create on this page (a sandbox, a key, …)'),
      row(['/'], 'Filter the list'),
      row(['?'], 'Show this list'),
      allNav().map(([, label, k]) => row(['g', k], `Go to ${label}`)),
      row(['Esc'], 'Close dialog or menu'))),
    actions: [{ label: 'Close', onClick: () => true }],
  });
}

// ---------------- boot ----------------
await loadSession();
render();
const refresh = () => { if (!document.hidden && shell) refreshShell(); };
setInterval(refresh, 30000);
addEventListener('focus', refresh); // at once: another tab may have dismissed a notice
