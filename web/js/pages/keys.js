// API keys: who can call the server in your name, with which rights, and until when.
import { h, icon, btn, time, ago, num } from '../dom.js';
import { api } from '../api.js';
import { pageHead, table, stats, status, loading, errorBox, modal, field, toast, toastErr, confirmDialog, secretDialog, menuButton, stateChip, empty, segmented, copyable } from '../ui.js';

const PRESETS = [
  ['read-only', 'Read only', 'Inspect sandboxes, files, snapshots and environments.'],
  ['full-sandbox', 'Full sandbox', 'Operate sandboxes: exec, files, prompt, ssh, desktop. No create or delete.'],
  ['ci', 'CI', 'Full sandbox, plus create, resume, fork and delete the sandboxes it created.'],
  ['admin', 'Admin', 'Everything, including account settings and other keys.'],
];
const TTLS = [['30d', '30 days'], ['90d', '90 days'], ['365d', '1 year'], ['never', 'Never']];
const sameSet = (a = [], b = []) => a.length === b.length && a.every((x) => b.includes(x));

export default async function (ctx) {
  ctx.title('API keys');
  const body = h('div', loading());
  let catalog = null, loaded = false;
  ctx.root.append(pageHead({ title: 'API keys', actions: btn('Create key', { kind: 'primary', onClick: create, attrs: { 'data-create': '' } }) }), body);

  async function load() {
    try {
      const r = await api.get('/api-keys', undefined, { signal: ctx.signal });
      catalog = r.catalog || null; loaded = true;
      // The keys of the viewed organization (or the personal account's). New keys go to it too.
      const sel = ctx.session.view?.type === 'org' ? ctx.session.view.id : '';
      const rank = (k) => (k.expired ? 0 : k.expiringSoon ? 1 : 2);
      const rows = (r.apiKeys || []).filter((k) => !k.sandboxId && (k.org || '') === sel).sort((a, b) => rank(a) - rank(b));
      body.replaceChildren(table({
        rows,
        emptyEl: empty({ title: 'No API keys yet', text: 'Scripts, SDKs and CI jobs use a key to sign in. The CLI gets its own when you run crowdvm login.', action: btn('Create key', { kind: 'primary', onClick: create }) }),
        cols: [
          { label: 'Name', render: (k) => [h('span.primary-cell', k.name || 'Unnamed'), h('span.sub', h('code', `${k.keyPrefix || 'cvm'}…${k.keyLastFour}`))] },
          { label: 'Can do', cls: 'wrap', render: scope },
          { label: 'Expires', render: (k) => (k.expired ? stateChip('expired') : !k.expiresAt ? h('span.faint', 'never') : k.expiringSoon ? status('warn', ago(k.expiresAt)) : h('span.muted', ago(k.expiresAt))) },
          { label: 'Last used', render: (k) => h('span.muted', k.lastUsedAt ? ago(k.lastUsedAt) : 'never') },
          { label: 'Requests, 30 days', cls: 'num', render: (k) => num(k.usage?.requests) },
          { label: '', cls: 'act', render: (k) => menuButton([
            { label: 'Usage…', onClick: () => usage(k) }, { label: 'Rotate…', onClick: () => rotate(k) },
            '-', { label: 'Revoke…', danger: true, onClick: () => revoke(k) },
          ], { title: `Actions for ${k.name}` }) },
        ],
      }));
    } catch (e) { if (e.name !== 'AbortError') loaded ? toastErr(e) : body.replaceChildren(errorBox(e, load)); }
  }

  // The preset or the number of actions, and what the key is limited to.
  function scope(k) {
    const s = k.scope || {}, a = s.actions || [], f = s.fleet, lim = [];
    const preset = PRESETS.find(([p]) => s.preset === p || (catalog?.presets?.[p] && sameSet(catalog.presets[p], a)));
    if (Array.isArray(s.sandboxes)) lim.push(`${s.sandboxes.length} sandbox${s.sandboxes.length === 1 ? '' : 'es'}`);
    if (Array.isArray(s.environments)) lim.push(`${s.environments.length} environment${s.environments.length === 1 ? '' : 's'}`);
    if (f) lim.push([`fleet ${f.namePrefix || ''}*`, ...Object.entries(f.labels || {}).map(([lk, lv]) => `${lk}=${lv}`)].join(' '));
    return h('div', preset ? preset[1] : a.includes('*') || !a.length ? 'Admin' : h('span', { title: a.join(', ') }, `${a.length} action${a.length === 1 ? '' : 's'}`),
      lim.length ? h('span.sub', `Only on ${lim.join(', ')}`) : null);
  }

  async function create() {
    let preset = 'full-sandbox', mode = 'preset', ttl = catalog?.defaultTtl || '90d';
    const name = h('input.input', { placeholder: 'GitHub Actions', maxlength: 80 });
    const presetBox = h('div.stack', { role: 'radiogroup', 'aria-label': 'Preset' }, PRESETS.map(([v, l, d]) =>
      h('label.check', h('input', { type: 'radio', name: 'preset', value: v, checked: v === preset, onchange: () => { preset = v; } }), h('div', h('div.t', l), h('div.d', d)))));
    const actions = h('div.checks', (catalog?.actions || ['sandbox.create', 'sandbox.read', 'sandbox.update', 'sandbox.stop', 'sandbox.resume', 'sandbox.fork', 'sandbox.delete', 'sandbox.delete-own', 'agent.prompt', 'exec', 'file.read', 'file.write', 'ssh', 'desktop', 'host', 'snapshot.read', 'snapshot.write', 'environment.read', 'environment.write', 'account.read', 'account.admin'])
      .filter((a) => a !== '*').map((a) => h('label.check', h('input', { type: 'checkbox', value: a }), h('code', a))));
    const scopeBox = h('div', { style: { marginTop: '8px' } });
    const drawScope = () => scopeBox.replaceChildren(mode === 'preset' ? presetBox : actions);
    const res = { ...catalog?.scopeResources };
    // The catalog's environment list may be empty; fall back to GET /environments.
    if (!res.environments?.length) res.environments = await api.get('/environments').then((r) => r.environments || [], () => []);
    const multi = (list, size, text) => (list?.length ? h('select.select', { multiple: true, size: Math.min(size, list.length), style: { height: 'auto', padding: '4px', backgroundImage: 'none' } }, list.map((s) => h('option', { value: s.id }, text(s)))) : null);
    const sbSel = multi(res.sandboxes, 5, (s) => `${s.name} (${s.id})`), envSel = multi(res.environments, 4, (s) => s.name);
    const picked = (sel) => (sel ? [...sel.selectedOptions].map((o) => o.value) : []);
    drawScope();
    modal({
      title: 'Create API key', wide: true, submit: true, desc: 'A key never reaches more than you can.',
      body: h('div.stack', { style: { gap: '20px' } },
        field('Name', name),
        h('div.field', h('span.label', 'It can'), segmented([['preset', 'Preset'], ['custom', 'Custom actions']], mode, (v) => { mode = v; drawScope(); }, 'Permission mode'), scopeBox),
        h('div.field', h('span.label', 'Expires after'), segmented(TTLS, ttl, (v) => { ttl = v; }, 'Expiry')),
        sbSel || envSel ? h('details.more', h('summary', icon('chevron', 'sm'), 'Limit it to sandboxes or environments'), h('div.stack',
          sbSel ? field('Sandboxes', sbSel, 'Ctrl or ⌘ click to pick several. None means all.') : null,
          envSel ? field('Environments', envSel, 'Sandboxes in these environments.') : null)) : null),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Create key', kind: 'primary', submit: true, onClick: async () => {
        const b = { name: name.value.trim() || 'API key', ttl };
        if (mode === 'preset') b.preset = preset;
        else { b.actions = [...actions.querySelectorAll('input:checked')].map((i) => i.value); if (!b.actions.length) throw new Error('Pick at least one action.'); }
        const sbs = picked(sbSel), envs = picked(envSel);
        if (sbs.length) b.sandboxIds = sbs;
        if (envs.length) b.environmentIds = envs;
        const r = await api.post('/api-keys/scoped', b);
        secretDialog({ title: 'API key created', desc: r.apiKey?.name, secret: r.secret,
          extra: h('div.stack', h('div.field', h('span.label', 'In a shell, for the CLI and SDKs'), copyable(`export CROWDVM_API_KEY=${r.secret}`), copyable(`export CROWDVM_API_BASE=${location.origin}/api/v1`)),
            h('div.field', h('span.label', 'In an HTTP request, as a header'), h('code', 'Authorization: Bearer cvm_…'))) });
        load();
      } }],
    });
  }

  async function rotate(k) {
    if (!(await confirmDialog({ title: `Rotate ${k.name}?`, desc: 'Issues a new secret. The old one stops working right away.', confirm: 'Rotate' }))) return;
    try { const r = await api.post(`/api-keys/${k.id}/rotate`, {}); secretDialog({ title: 'New secret', desc: k.name, secret: r.secret }); load(); } catch (e) { toastErr(e); }
  }
  async function revoke(k) {
    if (!(await confirmDialog({ title: `Revoke ${k.name}?`, desc: 'Requests with this key fail from now on. This cannot be undone.', confirm: 'Revoke', danger: true }))) return;
    try { await api.del(`/api-keys/${k.id}`); toast(`Revoked ${k.name}`); load(); } catch (e) { toastErr(e); }
  }
  async function usage(k) {
    const box = h('div', loading());
    const m = modal({ title: `Usage of ${k.name}`, wide: true, body: box, actions: [{ label: 'Close', onClick: () => true }] });
    try {
      const r = await api.get(`/api-keys/${k.id}/usage`);
      box.replaceChildren(
        stats([{ label: 'Requests, 30 days', value: num(r.usage?.requests) }, { label: 'Sandboxes created', value: num(r.resources?.sandboxes) }, { label: 'Last used', value: r.lastUsedAt ? ago(r.lastUsedAt) : 'never' }]),
        table({ rows: r.createdResources || [], emptyEl: h('p.faint', 'This key has not created anything.'), cols: [
          { label: 'Created with this key', render: (x) => (x.kind === 'sandbox' ? h('a.primary-cell', { href: `/sandboxes/${x.id}`, onclick: () => m.close() }, x.name || x.id) : h('span.primary-cell', x.name || x.id)) },
          { label: 'State', render: (x) => stateChip(x.state) },
          { label: 'Created', render: (x) => h('span.muted', time(x.createdAt)) },
        ] }));
    } catch (e) { box.replaceChildren(errorBox(e)); }
  }

  await load();
}
