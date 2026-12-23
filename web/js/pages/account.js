// Account: name, ways to sign in, email, what the server keeps, the CLI, close and erase.
// The theme and "Sign out" are in the account menu at the bottom of the sidebar.
import { h, icon, btn, time, dateTime, plural } from '../dom.js';
import { api, auth, request } from '../api.js';
import { pageHead, section, table, field, toast, toastErr, copyable, checkbox, modal, confirmDialog, loading, errorBox, menuButton } from '../ui.js';

const METHODS = { password: 'Username and password', email: 'Email sign-in code', agent: 'Agent identity' };
const methodName = (m) => METHODS[m] || m;
const bullets = (items) => h('ul.stack.tight', { style: { margin: 0, paddingLeft: '20px' } }, items.map((t) => h('li', t)));
const form = (save, ...kids) => h('form.form', { novalidate: true, onsubmit: async (e) => {
  e.preventDefault();
  const b = e.target.querySelector('[type=submit]');
  b.disabled = true;
  try { await save(); } catch (err) { toastErr(err); } finally { b.disabled = false; }
} }, kids);

export default async function (ctx) {
  ctx.title('Account');
  let me = ctx.session.me || {};

  async function reloadMe() {
    const r = await auth.me();
    ctx.session.me = me = r.user || r;
    ctx.refreshShell();
    draw();
  }

  function draw() {
    const signIn = h('div.stack.loose', loading()), privacy = h('div', loading());
    ctx.root.replaceChildren(
      pageHead({ title: 'Account', meta: [`@${me.login || me.username}`, me.createdAt && ['joined ', time(me.createdAt)], me.isAdmin && 'server admin'] }),
      ...(me.closed ? [closedNotice()] : []),
      h('div.stack.loose', [profile(), signIn, privacy, cli(), danger()].map((x) => h('div', x))));
    loadSignIn(signIn);
    loadPrivacy(privacy);
  }

  // ---------------- closed ----------------
  function closedNotice() {
    return h('div.notice.warn', { style: { marginBottom: '32px' } }, icon('lock'), h('div.stack',
      h('div', h('b', 'This account is closed. '), 'Its sandboxes are stopped, its API keys are revoked and nothing can be changed. ',
        me.purgedAt ? 'Its sandbox data is deleted. ' : ['Reopen it before ', h('b', dateTime(me.purgeAt)), ' to keep its sandbox data. '], 'Revoked API keys stay revoked.'),
      h('div', { style: { padding: '0 0 8px' } }, btn('Reopen account', { kind: 'primary', onClick: reopen }))));
  }
  async function reopen() {
    try {
      const r = await api.post('/account/reopen', {});
      toast(r.purged ? 'Account reopened. Its sandbox data was already deleted.' : 'Account reopened');
      await reloadMe();
    } catch (e) { toastErr(e); }
  }

  // ---------------- name ----------------
  function profile() {
    const name = h('input.input', { value: me.displayName || '', placeholder: me.login || me.username, maxlength: 80, disabled: !!me.closed });
    return section({ title: 'Profile', body: form(async () => {
      const displayName = name.value.trim();
      const r = await request('PATCH', '/auth/me', { displayName });
      ctx.session.me = me = r.user || { ...me, displayName };
      toast('Profile saved'); ctx.refreshShell();
    }, field('Display name', name, 'Members of your organizations see it.'), h('div.row', btn('Save', { kind: 'primary', type: 'submit', disabled: !!me.closed }))) });
  }

  // ---------------- ways to sign in, email ----------------
  async function loadSignIn(box) {
    let r;
    try { r = await api.get('/account/connections', undefined, { signal: ctx.signal }); }
    catch (e) {
      if (e.name === 'AbortError') return;
      // Older servers: only the sign-in methods on /auth/me.
      r = { legacy: true, connections: (me.connectionMethods || [me.connectionMethod]).filter(Boolean).map((m) => ({ method: m, primary: m === me.connectionMethod, address: m === 'email' ? me.email : null })) };
    }
    const conns = r.connections || [], closed = !!me.closed, many = conns.length > 1;
    const hasPassword = r.legacy || conns.some((c) => c.method === 'password');
    const reload = async () => { ctx.session.me = me = (await auth.me().then((x) => x.user || x, () => me)); await loadSignIn(box); };
    const act = (p, msg) => p.then(() => { toast(msg); return reload(); }).catch(toastErr);

    const current = r.notificationEmail && r.notificationEmail !== me.email ? r.notificationEmail : '';
    const email = h('input.input', { type: 'email', value: me.email || '', placeholder: 'you@example.com', autocomplete: 'email', disabled: closed });
    const notify = h('input.input', { type: 'email', value: current, placeholder: me.email || 'you@example.com', disabled: closed });
    const saveEmail = async () => {
      const v = email.value.trim(), n = notify.value.trim();
      if (!v && conns.length === 1 && conns[0].method === 'email') throw new Error('You sign in with email codes only, so you need an address.');
      const pending = v !== (me.email || '') ? (await request('PATCH', '/auth/me', { email: v })).emailPending : null;
      if (!r.legacy && n !== current) await api.patch('/account-settings', { notifyEmail: n });
      if (pending) return confirmEmail(pending.email, reload);
      toast('Email saved'); await reload();
    };
    box.replaceChildren(h('div', section({
        title: 'Sign-in', actions: btn(hasPassword ? 'Change password…' : 'Set a password…', { disabled: closed, onClick: () => password(hasPassword, reload) }),
        body: table({ rows: conns, cols: [
          { label: 'Method', render: (c) => [h('span.primary-cell', methodName(c.method)), c.address || c.login ? h('span.sub', c.address || c.login) : null] },
          many ? { label: 'Use', name: '', render: (c) => (c.primary ? h('span.muted', 'primary') : null) } : null,
          many && !r.legacy && !closed ? { label: h('span.sr-only', 'Actions'), cls: 'act', render: (c) => menuButton([
            !c.primary ? { label: 'Make primary', onClick: () => act(api.put('/account/connections/primary', { method: c.method }), 'Primary sign-in changed') } : null,
            '-', { label: 'Remove…', danger: true, onClick: async () => {
              if (await confirmDialog({ title: `Remove ${methodName(c.method).toLowerCase()}?`, desc: 'You can no longer sign in this way.', confirm: 'Remove', danger: true }))
                act(api.del(`/account/connections/${encodeURIComponent(c.method)}`), 'Sign-in method removed');
            } },
          ].filter((x, i, a) => x && (x !== '-' || a[i - 1])), { title: `Actions for ${methodName(c.method)}` }) } : null,
        ].filter(Boolean) }),
      })),
      h('div', section({ title: 'Email', body: form(saveEmail,
        field('Email', email, 'You can sign in with a code sent to it. Notices go here too.'),
        r.legacy ? null : field('Another address for notices', notify, 'Optional. For alerts about credits, failed stops and full disks.'),
        h('div.row', btn('Save', { kind: 'primary', type: 'submit', disabled: closed }))) })));
  }
  // A new address counts only after its owner enters the code sent to it.
  function confirmEmail(address, done) {
    const code = h('input.input.mono', { inputmode: 'numeric', autocomplete: 'one-time-code', maxlength: 12 });
    modal({ title: 'Confirm your email', desc: `We sent a code to ${address}. It is valid for 10 minutes.`, submit: true, keep: true,
      body: field('Code', code, 'Until you enter it, your old address stays.'),
      actions: [{ label: 'Cancel' }, { label: 'Confirm', kind: 'primary', submit: true, onClick: async () => {
        if (!code.value.trim()) throw new Error('Enter the code from the email.');
        await request('POST', '/auth/me/email/verify', { email: address, code: code.value.trim() }, { allow401: true });
        toast('Email saved'); done();
      } }] });
  }
  function password(change, done) {
    const cur = h('input.input', { type: 'password', autocomplete: 'current-password' });
    const next = h('input.input', { type: 'password', autocomplete: 'new-password', minlength: 8 });
    modal({ title: change ? 'Change password' : 'Set a password', submit: true,
      body: h('div.stack', change ? field('Current password', cur) : null, field('New password', next, 'At least 8 characters.')),
      actions: [{ label: 'Cancel' }, { label: 'Save password', kind: 'primary', submit: true, onClick: async () => {
        if (next.value.length < 8) throw new Error('Use at least 8 characters.');
        // The server answers 401 to a wrong current password. That must not end the session here.
        await request('POST', '/auth/password', { currentPassword: cur.value, newPassword: next.value }, { allow401: true });
        toast('Password changed'); done();
      } }] });
  }

  // ---------------- data and privacy ----------------
  async function loadPrivacy(box) {
    const show = (body) => box.replaceChildren(section({ title: 'Data and privacy', body }));
    const since = (on, at) => (on && at ? [' On since ', time(at), '.'] : null);
    const drawPolicy = (p) => show(h('div.form', [
      ['enabled', 'Zero data retention', ['A sandbox is deleted as soon as it stops, for any reason. No saved snapshots.', since(p.enabled, p.enabledAt)]],
      ['snapshotsOff', 'Snapshots off', ['New sandboxes keep no disk when they stop. You cannot resume or fork them.', since(p.snapshotsOff, p.snapshotsOffAt)]],
      ['monitoringOff', 'Monitoring off', ['New sandboxes keep no command history, process list or metrics.', since(p.monitoringOff, p.monitoringOffAt)]],
    ].map(([key, title, desc]) => {
      const el = checkbox(key, title, desc, !!p[key]), input = el.querySelector('input');
      input.disabled = !!me.closed;
      input.addEventListener('change', () => change(input, key));
      return el;
    })));
    async function change(input, key) {
      const on = input.checked, body = { [key]: on }, typed = 'delete archived sandbox data';
      if (key === 'enabled' && on) {
        const ok = await confirmDialog({
          title: 'Turn on zero data retention?', desc: 'This deletes data now. Turning it off later does not bring anything back.', danger: true, confirm: 'Turn on and delete', typeToConfirm: typed,
          body: bullets(['Every stopped sandbox is deleted, with its disk.', 'Every saved snapshot is deleted.', 'From now on a sandbox is deleted as soon as it stops, and you cannot save snapshots.']),
        });
        if (!ok) { input.checked = false; return; }
        body.confirmation = typed;
      }
      input.disabled = true;
      try {
        const r = await api.patch('/account/data-retention', body);
        toast(key === 'enabled' && on ? `Zero data retention is on${r.queuedSandboxes ? `. Deleting ${plural(r.queuedSandboxes, 'stopped sandbox', 'stopped sandboxes')}` : ''}` : 'Saved');
        drawPolicy(r);
      } catch (e) { input.checked = !on; input.disabled = false; toastErr(e); }
    }
    try { drawPolicy(await api.get('/account/data-retention', undefined, { signal: ctx.signal })); }
    catch (e) { if (e.name !== 'AbortError') show(errorBox(e, () => loadPrivacy(box))); }
  }

  // ---------------- CLI ----------------
  const cli = () => section({ title: 'Use the CLI', body: h('div.form',
    h('div.stack.tight', copyable(`crowdvm login --server ${location.origin}`), h('span.small.faint', 'You approve it once in this browser. The CLI then gets its own API key.')),
    h('div.stack.tight', copyable(`export CROWDVM_API_BASE=${location.origin}/api/v1`), h('span.small.faint', 'For agents and scripts. Put an ', h('a', { href: '/keys' }, 'API key'), ' in ', h('code', 'CROWDVM_API_KEY'), '.'))) });

  // ---------------- close, erase ----------------
  function danger() {
    const row = (text, label, onClick) => h('div.row.between', { style: { gap: '16px' } }, h('span.grow.muted', text), btn(label, { kind: 'danger', onClick }));
    return section({ title: me.closed ? 'Erase account' : 'Close or erase account', body: h('div.form',
      me.closed ? null : row('Stop everything and lock the account. You can reopen it within 30 days.', 'Close account…', close),
      row('Delete all your data and your identity now. This cannot be undone.', 'Erase account…', erase)) });
  }
  async function close() {
    const typed = 'close my account';
    if (!(await confirmDialog({
      title: 'Close your account?', desc: 'You can reopen it here within 30 days. After that its sandbox data is deleted for good.', danger: true, confirm: 'Close account', typeToConfirm: typed,
      body: bullets(['Running sandboxes are stopped. Their disks are saved.', 'Every API key is revoked, also the ones of the CLI. Reopening does not restore them.',
        'Other browsers and CLIs are signed out.', 'Nothing can be created or changed while it is closed.']),
    }))) return;
    try {
      const r = await api.post('/account/close', { confirmation: typed });
      toast(`Account closed${r.stoppedSandboxes ? `. Stopping ${plural(r.stoppedSandboxes, 'sandbox', 'sandboxes')}` : ''}`);
      await reloadMe();
    } catch (e) { toastErr(e); }
  }
  async function erase() {
    const typed = 'erase my account';
    if (!(await confirmDialog({
      title: 'Erase your account?', desc: 'This happens now and cannot be undone.', danger: true, confirm: 'Erase everything', typeToConfirm: typed,
      body: h('div.stack', bullets(['Every sandbox, disk and saved snapshot is deleted.', 'Webhooks, telemetry export and API keys are removed.',
        'Your username, email, name and password are deleted and you leave every organization.', 'You are signed out everywhere and cannot sign in again.']),
      h('p.small.faint', 'The credit history and the audit log stay, without your identity.')),
    }))) return;
    try { await api.post('/account/erase', { confirmation: typed }); ctx.session.me = null; location.href = '/login'; }
    catch (e) { toastErr(e); }
  }

  draw();
}
