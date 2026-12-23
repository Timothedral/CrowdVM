// Server admin: the accounts on this server, signup codes, and how long stopped sandboxes are kept.
import { h, btn, time, num, plural, patch } from '../dom.js';
import { api } from '../api.js';
import { pageHead, section, table, status, loading, errorBox, modal, field, toast, toastErr, confirmDialog, secretDialog, menuButton, checkbox, empty, segmented, searchBox } from '../ui.js';

const CANCEL = { label: 'Cancel' };
const off = (u) => u.suspended || u.disabled;
const uid = (u) => encodeURIComponent(u.id);

export default async function (ctx) {
  ctx.title('Admin');
  if (!ctx.session.me?.isAdmin) return ctx.root.append(pageHead({ title: 'Admin' }), empty({ title: 'Admins only', text: 'This page is for the admins of this server.' }));
  let list = null, q = '';
  const me = ctx.session.me;
  const users = h('div', loading()), codes = h('div', loading()), ret = h('div', loading());
  const toolbar = h('div.toolbar', { hidden: true }, searchBox('Filter by name, email…', (v) => { q = v; drawUsers(); }));
  ctx.root.append(
    pageHead({ title: 'Admin', actions: btn('New user…', { kind: 'primary', onClick: newUser, attrs: { 'data-create': '' } }) }),
    section({ title: 'Users', body: [toolbar, users] }),
    section({ title: 'Signup codes', actions: btn('New code…', { onClick: newCode }), hint: ['A new user needs a code to sign up, unless the server runs with ', h('code', '--open-signup'), '.'], body: codes }),
    section({ title: 'Stopped sandboxes', body: ret }));

  // GET into a box: draw the answer, or an error with a retry.
  const load = async (box, get, draw) => {
    try { draw(await get()); }
    catch (e) { if (e.name !== 'AbortError') box.replaceChildren(errorBox(e, () => load(box, get, draw))); }
  };
  const loadUsers = () => load(users, () => api.get('/admin/users', undefined, { signal: ctx.signal }), (r) => { list = r.users || []; drawUsers(); });
  const loadCodes = () => load(codes, () => api.get('/admin/invite-codes', undefined, { signal: ctx.signal }), drawCodes);
  const loadRetention = () => load(ret, () => api.get('/admin/retention', undefined, { signal: ctx.signal }), drawRetention);

  // ---------------- users ----------------
  const patchUser = (u, body, msg) => api.patch(`/admin/users/${uid(u)}`, body).then(() => { toast(msg); loadUsers(); }, toastErr);
  function drawUsers() {
    if (!list) return;
    toolbar.hidden = list.length < 8;
    const rows = list.filter((u) => !q || [u.login, u.displayName, u.email].some((s) => s && s.toLowerCase().includes(q)));
    patch(users, rows, () => table({
      rows, rowLabel: (u) => u.login, emptyEl: empty({ title: 'No matches', text: 'No user matches this filter.' }),
      cols: [
        { label: 'Name', render: (u) => [h('span.primary-cell', u.displayName || u.login), h('span.sub', [`@${u.login}`, u.email, u.isAdmin && 'admin', u.serviceAccount && 'service account'].filter(Boolean).join(' · '))] },
        { label: 'Status', name: '', render: (u) => (off(u) ? status('off', 'suspended') : u.closed ? status('off', 'closed') : null) },
        { label: 'Credits', cls: 'num', render: (u) => num(u.credits, 2) },
        { label: 'Running', cls: 'num', render: (u) => num(u.activeSandboxes ?? 0) },
        { label: 'Joined', cls: 'hide-sm', render: (u) => h('span.muted', time(u.createdAt)) },
        { label: h('span.sr-only', 'Actions'), cls: 'act', render: (u) => menuButton([
          { label: 'Grant credits…', onClick: () => grant(u) },
          { label: 'Limits…', onClick: () => limits(u) },
          { label: 'Set password…', onClick: () => setPassword(u) },
          ...(u.id === me.id ? [] : [
            { label: u.isAdmin ? 'Remove admin rights' : 'Make admin', onClick: () => patchUser(u, { admin: !u.isAdmin }, u.isAdmin ? `${u.login} is no longer an admin` : `${u.login} is now an admin`) },
            '-', off(u) ? { label: 'End suspension', onClick: () => patchUser(u, { disabled: false }, `${u.login} can sign in again`) }
              : { label: 'Suspend…', danger: true, onClick: () => suspend(u) }]),
        ], { title: `Actions for ${u.login}` }) },
      ],
    }));
  }
  async function suspend(u) {
    if (await confirmDialog({ title: `Suspend ${u.login}?`, desc: 'They are signed out and cannot use their API keys until you end the suspension.', confirm: 'Suspend', danger: true })) patchUser(u, { disabled: true }, `${u.login} is suspended`);
  }
  function newUser() {
    const login = h('input.input.mono', { autocomplete: 'off', spellcheck: 'false' }), pw = h('input.input', { type: 'password', autocomplete: 'new-password' });
    const email = h('input.input', { type: 'email', placeholder: 'optional' }), credits = h('input.input', { type: 'number', step: 'any', placeholder: 'server default' });
    const admin = checkbox('admin', 'Admin', 'Can manage users, nodes and server settings.');
    modal({ title: 'New user', submit: true,
      body: [h('div.fields', field('Username', login), field('Password', pw, 'At least 8 characters.'), field('Email', email), field('Starting credits', credits)), admin],
      actions: [CANCEL, { label: 'Create', kind: 'primary', submit: true, onClick: async () => {
        const username = login.value.trim();
        await api.post('/admin/users', { username, password: pw.value, email: email.value.trim() || undefined,
          admin: admin.querySelector('input').checked, credits: credits.value === '' ? undefined : Number(credits.value) });
        toast(`Created ${username}`); loadUsers();
      } }] });
  }
  function grant(u) {
    const amount = h('input.input', { type: 'number', step: 'any', placeholder: '10' }), reason = h('input.input', { placeholder: 'optional' });
    modal({ title: `Grant credits to ${u.login}`, submit: true, desc: `Balance now: ${num(u.credits, 2)} credits.`,
      body: h('div.stack', field('Credits', amount, 'A negative number takes credits away.'), field('Reason', reason, 'They see it in their credit history.')),
      actions: [CANCEL, { label: 'Grant', kind: 'primary', submit: true, onClick: async () => {
        const n = Number(amount.value);
        if (!n) throw new Error('Enter a number other than 0.');
        await api.post(`/admin/users/${uid(u)}/credits`, { amount: n, reason: reason.value.trim() || undefined });
        toast(`${n > 0 ? 'Granted' : 'Removed'} ${num(Math.abs(n), 2)} credits`); loadUsers(); ctx.refreshShell();
      } }] });
  }
  function setPassword(u) {
    const pw = h('input.input', { type: 'password', autocomplete: 'new-password' });
    modal({ title: `Set a password for ${u.login}`, submit: true, body: field('New password', pw, 'At least 8 characters. Tell them over a safe channel.'),
      actions: [CANCEL, { label: 'Set password', kind: 'primary', submit: true, onClick: async () => {
        if (pw.value.length < 8) throw new Error('Use at least 8 characters.');
        await api.patch(`/admin/users/${uid(u)}`, { password: pw.value }); toast('Password set');
      } }] });
  }

  // Limits of one wallet. [API field, label, hint, type]
  const LIMITS = [
    ['monthlyCredits', 'Credits added each month', null, 'float'],
    ['creditCapMonthly', 'Most credits spent in a month', 'Sandboxes stop when it is reached.', 'float'],
    ['lowCreditAlert', 'Warn when the balance is below', 'With a notice and a mail.', 'float'],
    ['maxActive', 'Sandboxes at once', null, 'int'],
    ['startsPerMinute', 'Starts per minute', null, 'int'],
    ['startsPerHour', 'Starts per hour', null, 'int'],
    ['startsPerDay', 'Starts per day', null, 'int'],
    ['savedSnapshotAllowance', 'Saved snapshots', null, 'int'],
    ['maxTtlSeconds', 'Longest auto-stop, in hours', 'No sandbox runs longer without a restart.', 'hours'],
  ];
  async function limits(u) {
    const box = h('div', loading()), inputs = {}, sizes = ['small', 'default', 'large', 'xlarge'];
    modal({ title: `Limits for ${u.login}`, wide: true, desc: 'An empty field uses the server default.', body: box,
      actions: [CANCEL, { label: 'Save', kind: 'primary', submit: true, onClick: async () => {
        if (!inputs.maxActive) throw new Error('The limits are not loaded yet.');
        const body = {};
        for (const [k, , , t] of LIMITS) {
          const v = inputs[k].value.trim();
          body[k] = v === '' ? null : t === 'hours' ? Math.round(Number(v) * 3600) : t === 'int' ? parseInt(v, 10) : Number(v);
        }
        const chosen = sizes.filter((z) => box.querySelector(`input[value=${z}]`).checked);
        if (!chosen.length) throw new Error('Allow at least one size.');
        body.allowedSizes = chosen.length === sizes.length ? null : chosen;
        await api.put(`/admin/policies/${uid(u)}`, body); toast('Limits saved');
      } }] });
    const { policy: p } = await api.get(`/admin/policies/${uid(u)}`, undefined, { signal: ctx.signal }).catch((e) => { box.replaceChildren(errorBox(e)); return {}; });
    if (!p) return;
    box.replaceChildren(h('div.stack',
      h('div.fields', LIMITS.map(([k, label, hint, t]) => {
        const v = p[k] == null ? '' : t === 'hours' ? p[k] / 3600 : p[k], eff = p.effective || {};
        inputs[k] = h('input.input', { type: 'number', step: t === 'int' ? '1' : 'any', min: 0, value: v, placeholder: k in eff && p[k] == null ? `default: ${eff[k] ?? 'no limit'}` : 'server default' });
        return field(label, inputs[k], hint);
      })),
      h('div.field', h('span.label', 'Allowed sizes'), h('div.row.wrap', { style: { gap: '4px 16px' } }, sizes.map((z) =>
        h('label.check', h('input', { type: 'checkbox', name: 'size', value: z, checked: !p.allowedSizes?.length || p.allowedSizes.includes(z) }), z))))));
    inputs.monthlyCredits.focus();
  }

  // ---------------- signup codes ----------------
  const codeState = (c) => (c.revokedAt ? 'revoked' : c.expiresAt && new Date(c.expiresAt) < Date.now() ? 'expired' : c.maxUses && c.uses >= c.maxUses ? 'used up' : null);
  function drawCodes(r) {
    const rows = [...(r.inviteCodes || [])].sort((a, b) => !!codeState(a) - !!codeState(b)); // the ones that still work first
    codes.replaceChildren(table({ rows, emptyEl: h('p.faint', 'No codes yet.'), cols: [
      { label: 'Code', render: (c) => [h('code', `${c.prefix}…`), c.note ? h('span.sub', c.note) : null] },
      { label: 'Used', cls: 'num', render: (c) => `${num(c.uses)}${c.maxUses ? ` / ${num(c.maxUses)}` : ''}` },
      { label: 'Expires', render: (c) => (codeState(c) ? status('off', codeState(c)) : c.expiresAt ? time(c.expiresAt) : 'never') },
      { label: h('span.sr-only', 'Actions'), cls: 'act', render: (c) => (codeState(c) ? null : btn('Revoke…', { size: 'sm', title: `Revoke ${c.prefix}`, onClick: () => revoke(c) })) },
    ] }));
  }
  async function revoke(c) {
    if (await confirmDialog({ title: `Revoke ${c.prefix}…?`, desc: 'Nobody can sign up with it any more. Users who already did stay.', confirm: 'Revoke', danger: true }))
      api.del(`/admin/invite-codes/${encodeURIComponent(c.id)}`).then(() => { toast('Code revoked'); loadCodes(); }, toastErr);
  }
  function newCode() {
    const note = h('input.input', { placeholder: 'for the lab team' }), uses = h('input.input', { type: 'number', min: 1, placeholder: '1' });
    const ttl = segmented([['86400', '1 day'], ['604800', '7 days'], ['2592000', '30 days']], '604800', null, 'Valid for');
    modal({ title: 'New signup code', submit: true,
      body: h('div.stack', field('Note', note, 'Optional. Only admins see it.'), field('How many people can use it', uses), h('div.field', h('span.label', 'Valid for'), ttl)),
      actions: [CANCEL, { label: 'Create', kind: 'primary', submit: true, onClick: async () => {
        const r = await api.post('/admin/invite-codes', { note: note.value.trim(), maxUses: Number(uses.value) || 1, ttlSeconds: Number(ttl.value) });
        secretDialog({ title: 'Signup code created', secret: r.signupUrl || r.code, extra: r.signupUrl ? h('div.stack.tight', h('span.small.muted', 'Or only the code:'), h('code', { style: { overflowWrap: 'anywhere' } }, r.code)) : null });
        loadCodes();
      } }] });
  }

  // ---------------- retention ----------------
  function drawRetention({ retention: r }) {
    const days = h('input.input', { type: 'number', min: 1, value: r.stoppedDays, style: { width: '96px' } }), rep = r.lastReport || {};
    const mode = segmented([['enforce', 'Delete'], ['report', 'Only report'], ['off', 'Do nothing']], r.mode, null, 'What happens then');
    const save = async (e) => {
      e.preventDefault();
      const n = Number(days.value);
      if (!(n >= 1)) return toast('Enter at least 1 day.', 'err');
      // Ask when the next run can delete more than before.
      if (mode.value === 'enforce' && (r.mode !== 'enforce' || n < r.stoppedDays) && !(await confirmDialog({ title: `Delete after ${plural(n, 'day')}?`, danger: true, confirm: 'Delete old data',
        desc: `The next run deletes the disks of all sandboxes that are stopped for more than ${plural(n, 'day')}. They cannot be resumed.` }))) return;
      try { await api.put('/admin/retention', { mode: mode.value, stoppedDays: n }); toast('Saved'); loadRetention(); } catch (err) { toastErr(err); }
    };
    ret.replaceChildren(h('form.form', { novalidate: true, onsubmit: save },
      field('Days a stopped sandbox keeps its disk', days),
      h('div.field', h('span.label', 'After that'), mode, h('div.hint', 'A deleted disk cannot come back: its sandbox cannot be resumed.')),
      h('p.small.faint', r.lastRunAt ? ['Last run ', time(r.lastRunAt), `: ${plural(rep.expiredSandboxes ?? 0, 'sandbox', 'sandboxes')} and ${plural(rep.olderSnapshots ?? 0, 'older snapshot')} ${rep.mode === 'enforce' ? 'deleted' : 'would be deleted'}.`] : 'It has not run yet.'),
      h('div.row', btn('Save', { kind: 'primary', type: 'submit' }))));
  }

  await Promise.all([loadUsers(), loadCodes(), loadRetention()]);
}
