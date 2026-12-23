// The organization the dashboard shows: members, invites, default visibility, and its actions in the page head.
// Below it: all organizations of the account. In the personal view the page is only that list.
import { h, btn, time, num } from '../dom.js';
import { api, isMissing } from '../api.js';
import { pageHead, section, table, loading, errorBox, modal, field, toast, toastErr, confirmDialog, empty, secretDialog, menuButton, copyable } from '../ui.js';

const nameOf = (x) => x.displayName || x.login;
const CANCEL = { label: 'Cancel' };

export default async function (ctx) {
  ctx.title('Organization');
  const myId = ctx.session.me?.id;

  async function load() {
    const view = ctx.session.view?.type === 'org' ? ctx.session.view : null;
    if (!ctx.root.hasChildNodes()) ctx.root.append(pageHead(view ? { title: view.name, crumbs: [{ label: 'Organization' }] } : { title: 'Organization' }), loading());
    try {
      const orgs = (await api.get('/orgs', undefined, { signal: ctx.signal })).orgs || [];
      const org = orgs.find((o) => o.type === 'org' && o.id === view?.id);
      const parts = org ? await one(org) : [pageHead({ title: 'Organization', actions: orgs.some((o) => o.type === 'org') ? createButtons() : null })];
      const list = orgs.some((o) => o.type === 'org') ? orgTable(orgs, org) : empty({ title: 'No organization yet',
        text: 'In an organization a team shares sandboxes, environments and credits. Your snapshots and personal environments stay yours.', action: h('div.row.wrap', { style: { justifyContent: 'center' } }, createButtons()) });
      ctx.root.replaceChildren(...parts, org ? section({ title: 'Your organizations', actions: menuButton([{ label: 'New organization…', onClick: create }, { label: 'Join with a code…', onClick: joinCode }], { label: 'Add', title: 'Add an organization' }), body: list }) : list);
    } catch (e) { if (e.name !== 'AbortError') ctx.root.replaceChildren(pageHead({ title: 'Organization' }), errorBox(e, load)); }
  }

  // ---------------- all organizations ----------------
  const createButtons = () => [btn('Join with a code…', { onClick: joinCode }), btn('New organization…', { kind: 'primary', onClick: create, attrs: { 'data-create': '' } })];
  const orgTable = (orgs, shown) => table({ rows: orgs, onRow: (o) => ctx.setView(o.id), rowLabel: (o) => o.name, cols: [
    { label: 'Name', render: (o) => {
      const here = shown ? o.id === shown.id : o.type === 'personal';
      return [here ? h('span.primary-cell', o.name) : h('button.link.primary-cell', { type: 'button', title: 'Show it in the dashboard', onclick: () => ctx.setView(o.id) }, o.name),
        h('span.sub', [o.type === 'personal' ? 'personal' : null, here ? 'shown now' : null].filter(Boolean).join(' · '))];
    } },
    { label: 'Your role', render: (o) => (o.type === 'personal' ? null : o.role) },
    { label: 'Members', cls: 'num', render: (o) => (o.type === 'personal' ? null : num(o.memberCount ?? 1)) },
    { label: 'CLI and API keys', render: (o) => (o.active ? 'billed here' : btn('Bill here', { size: 'sm', title: `The CLI and API keys bill ${o.name} when they name no organization`, onClick: () => bill(o) })) },
  ] });
  async function bill(o) {
    try { await api.patch('/orgs/active', { org: o.type === 'personal' ? null : o.id }); toast(`The CLI and API keys now bill ${o.name}`); await ctx.refreshShell(); load(); } catch (e) { toastErr(e); }
  }

  // ---------------- one organization ----------------
  async function one(org) {
    const isOwner = org.role === 'owner', manage = isOwner || org.role === 'admin';
    const base = `/orgs/${encodeURIComponent(org.id)}`;
    let m = null, err = null;
    try { m = await api.get(`${base}/members`, undefined, { signal: ctx.signal }); } catch (e) { if (e.name === 'AbortError') throw e; err = e; }
    if (m && manage) { try { m.invites = (await api.get(`${base}/invites`, undefined, { signal: ctx.signal })).invites; } catch { /* older servers list invites with members */ } }
    const members = m?.members || [], invites = (m?.invites || []).filter((i) => !i.status || i.status === 'pending');

    const setRole = (x, role) => api.patch(`${base}/members/${x.id}`, { role }).then(() => toast('Role saved'), (e) => { toastErr(e); load(); });
    const memberTable = () => table({ rows: members, cols: [
      { label: 'Name', render: (x) => [h('span.primary-cell', nameOf(x)), h('span.sub', `@${x.login}${x.id === myId ? ' · you' : ''}`)] },
      // Ownership moves only through "Transfer ownership…", so the owner's role is not a select.
      { label: 'Role', render: (x) => (manage && x.id !== myId && x.role !== 'owner'
        ? h('select.select.sm', { 'aria-label': `Role of ${x.login}`, onchange: (e) => setRole(x, e.target.value) }, ['member', 'admin'].map((r) => h('option', { value: r, selected: r === x.role }, r)))
        : x.role) },
      { label: 'Limits', render: (x) => [x.concurrentCap != null && `${num(x.concurrentCap)} at once`, x.usageCapCredits != null && `${num(x.usageCapCredits, 1)} credits a month`].filter(Boolean).join(' · ') || null },
      { label: 'Joined', cls: 'hide-sm', render: (x) => h('span.muted', time(x.joinedAt)) },
      manage ? { label: h('span.sr-only', 'Actions'), cls: 'act', render: (x) => (x.role === 'owner' && !isOwner ? null : menuButton([
        { label: 'Limits…', onClick: () => limits(base, x) },
        ...(x.id !== myId ? ['-', { label: 'Remove…', danger: true, onClick: () => removeMember(base, x) }] : []),
      ], { title: `Actions for ${x.login}` })) } : null,
    ].filter(Boolean) });

    const visibility = h('div.stack', { role: 'radiogroup', 'aria-label': 'Who can use new sandboxes' }, [
      ['shared', 'Shared with members', 'Every member can open them, run commands in them and prompt their agents.'],
      ['private', 'Private to their creator', 'Other members can see and stop them, nothing else.'],
    ].map(([v, t, d]) => h('label.check', h('input', { type: 'radio', name: 'vis', value: v, checked: (org.newSandboxesPrivate ? 'private' : 'shared') === v,
      onchange: () => api.patch(base, { newSandboxesPrivate: v === 'private' }).then(() => toast('Saved'), (e) => { toastErr(e); load(); }) }), h('div', h('div.t', t), h('div.d', d)))));

    return [
      pageHead({
        crumbs: [{ label: 'Organization' }], title: org.name,
        meta: [org.role === 'owner' ? 'You own it' : `You are ${org.role === 'admin' ? 'an admin' : 'a member'}`, org.active && 'the CLI and API keys bill it'],
        actions: [
          manage && !isMissing(err) ? btn('Invite…', { kind: 'primary', onClick: () => invite(base), attrs: { 'data-create': '' } }) : null,
          menuButton(isOwner ? [{ label: 'Rename…', onClick: () => rename(base, org) }, { label: 'Transfer ownership…', onClick: () => transfer(base, org, members) },
            '-', { label: 'Delete…', danger: true, onClick: () => remove(base, org, members) }]
            : [{ label: 'Leave…', danger: true, onClick: () => leave(base, org) }], { kind: '', title: `More actions for ${org.name}` }),
        ],
      }),
      section({ title: 'Members', count: members.length || null, body: !err ? memberTable() : isMissing(err) ? h('p.faint', 'This server does not list members.') : errorBox(err, load) }),
      invites.length ? section({ title: 'Open invites', count: invites.length, body: table({ rows: invites, cols: [
        { label: 'For', render: (i) => h('span.primary-cell', i.login || i.email || 'Anyone with the link') },
        { label: 'Role', render: (i) => i.role },
        { label: 'Sent', render: (i) => h('span.muted', time(i.createdAt)) },
        manage ? { label: h('span.sr-only', 'Actions'), cls: 'act', render: (i) => btn('Revoke…', { size: 'sm', onClick: () => revoke(base, i) }) } : null,
      ].filter(Boolean) }) }) : null,
      section({ title: 'New sandboxes', hint: 'A sandbox with its creator’s personal logins is always private.',
        body: manage ? visibility : h('p', org.newSandboxesPrivate ? 'Private to their creator.' : 'Shared with members.') }),
    ].filter(Boolean);
  }

  // Limits of one member on the organization's credits. The server stops (and saves) sandboxes above them.
  function limits(base, x) {
    const conc = h('input.input', { type: 'number', min: 0, step: 1, value: x.concurrentCap ?? '', placeholder: 'no limit' });
    const usage = h('input.input', { type: 'number', min: 0, step: 'any', value: x.usageCapCredits ?? '', placeholder: 'no limit' });
    modal({ title: `Limits for ${nameOf(x)}`, submit: true, desc: 'They count for the organization sandboxes this member starts. Sandboxes above a limit are stopped and saved.',
      body: h('div.fields', field('Sandboxes at once', conc), field('Credits per month', usage)),
      actions: [CANCEL, { label: 'Save', kind: 'primary', submit: true, onClick: async () => {
        const c = conc.value.trim(), u = usage.value.trim();
        await api.patch(`${base}/members/${x.id}`, { concurrentCap: c === '' ? null : parseInt(c, 10), ...(u === '' ? { clearUsageCap: true } : { usageCapCredits: Number(u) }) });
        toast('Limits saved'); load();
      } }] });
  }
  async function removeMember(base, x) {
    if (await confirmDialog({ title: `Remove ${nameOf(x)}?`, desc: 'Their organization sandboxes must be stopped first. The sandboxes they created go back to their personal account.', confirm: 'Remove', danger: true }))
      api.del(`${base}/members/${x.id}`).then(() => { toast(`Removed ${nameOf(x)}`); load(); }, toastErr);
  }
  async function revoke(base, i) {
    if (await confirmDialog({ title: 'Revoke this invite?', desc: `The link${i.login || i.email ? ` for ${i.login || i.email}` : ''} stops working.`, confirm: 'Revoke', danger: true }))
      api.del(`${base}/invites/${i.id}`).then(() => { toast('Invite revoked'); load(); }, toastErr);
  }
  async function leave(base, org) {
    if (!(await confirmDialog({ title: `Leave ${org.name}?`, desc: 'Stop your sandboxes in it first. They go back to your personal account.', confirm: 'Leave', danger: true }))) return;
    try { await api.del(`${base}/members/me`); toast(`You left ${org.name}`); await ctx.refreshShell(); ctx.nav('/org'); } catch (e) { toastErr(e); }
  }
  function rename(base, org) {
    const name = h('input.input', { value: org.name });
    modal({ title: `Rename ${org.name}`, submit: true, body: field('Name', name, ['Scripts that pass ', h('code', '--org'), ' with the old name must change. The id stays.']),
      actions: [CANCEL, { label: 'Rename', kind: 'primary', submit: true, onClick: async () => {
        if (!name.value.trim()) throw new Error('Enter a name.');
        await api.patch(base, { name: name.value.trim() }); toast('Renamed'); await ctx.refreshShell(); load();
      } }] });
  }
  // Owner only: another member becomes the owner, and the owner a member.
  function transfer(base, org, members) {
    const others = members.filter((x) => x.id !== myId);
    if (!others.length) return modal({ title: `Transfer ownership of ${org.name}`, desc: 'The new owner must be a member. Invite someone first.', actions: [{ label: 'Close', kind: 'primary' }] });
    const to = h('select.select', others.map((x) => h('option', { value: x.login }, `${nameOf(x)} (@${x.login}, ${x.role})`)));
    modal({ title: `Transfer ownership of ${org.name}`, submit: true, desc: 'The new owner controls members, credits, the name and deletion. You become a member.', body: field('New owner', to),
      actions: [CANCEL, { label: 'Transfer…', kind: 'primary', submit: true, onClick: async () => {
        const x = others.find((y) => y.login === to.value);
        if (!(await confirmDialog({ title: `Make ${nameOf(x)} the owner?`, desc: `You become a member of ${org.name}. You cannot undo this yourself.`, confirm: 'Transfer ownership', danger: true }))) return false;
        await api.post(`${base}/transfer`, { user: x.login });
        toast(`${nameOf(x)} now owns ${org.name}`); await ctx.refreshShell(); load();
      } }] });
  }
  async function remove(base, org, members) {
    // The server deletes an organization only when its owner is the last member.
    if (members.length > 1) return modal({ title: `Delete ${org.name}?`, desc: 'Remove the other members first. You can delete it when you are its last member.', actions: [{ label: 'Close', kind: 'primary' }] });
    if (!(await confirmDialog({ title: `Delete ${org.name}?`, danger: true, confirm: 'Delete organization', typeToConfirm: org.name,
      desc: 'Stop its sandboxes first. They go back to the personal accounts of their creators, and its API keys are revoked. This cannot be undone.' }))) return;
    try { await api.del(base); toast(`Deleted ${org.name}`); await ctx.refreshShell(); ctx.nav('/org'); } catch (e) { toastErr(e); }
  }

  // ---------------- create, invite, join ----------------
  const open = async (id) => { await ctx.refreshShell(); if (id) ctx.setView(id); else load(); };
  function create() {
    const name = h('input.input', { placeholder: 'acme' });
    modal({ title: 'New organization', submit: true, desc: 'You own it. Invite people with a link afterwards.', body: field('Name', name),
      actions: [CANCEL, { label: 'Create', kind: 'primary', submit: true, onClick: async () => {
        if (!name.value.trim()) throw new Error('Enter a name.');
        const r = await api.post('/orgs', { name: name.value.trim() });
        await open(r.org?.id);
      } }] });
  }
  function invite(base) {
    const email = h('input.input', { type: 'email', placeholder: 'dana@example.com', autocomplete: 'off' });
    const role = h('select.select', ['member', 'admin'].map((r) => h('option', { value: r }, r)));
    modal({ title: 'Invite a member', submit: true, desc: 'You get a link to send them.',
      body: h('div.fields', field('Email', email, 'Optional. The server also mails the link if it can send mail.'), field('Role', role)),
      actions: [CANCEL, { label: 'Create invite', kind: 'primary', submit: true, onClick: async () => {
        const r = await api.post(`${base}/invites`, { email: email.value.trim() || undefined, role: role.value });
        const link = r.url || (r.code ? `${location.origin}/invite?code=${r.code}` : null);
        if (link) secretDialog({ title: 'Invite created', desc: 'Whoever opens this link while signed in joins the organization. It works once, for 14 days.', secret: link,
          extra: r.code ? h('div.stack.tight', h('span.small.muted', 'Or in a terminal:'), copyable(`crowdvm org join ${r.code}`)) : null });
        else toast('Invite sent');
        load();
      } }] });
  }
  function joinCode() {
    const code = h('input.input.mono', { placeholder: 'cvi_… or the invite link', autocomplete: 'off', spellcheck: 'false' });
    modal({ title: 'Join an organization', submit: true, body: field('Invite code or link', code),
      actions: [CANCEL, { label: 'Join', kind: 'primary', submit: true, onClick: async () => {
        const v = code.value.trim(), c = v.includes('code=') ? new URL(v, location.href).searchParams.get('code') : v;
        if (!c) throw new Error('Paste the invite code or link.');
        const r = await api.post('/org-invites/accept', { code: c });
        toast(`Joined ${r.org?.name || 'the organization'}`); await open(r.org?.id);
      } }] });
  }

  await load();
}
