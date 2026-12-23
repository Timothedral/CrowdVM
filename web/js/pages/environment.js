// One environment: what its sandboxes get (variables, files, repositories, credentials), who may use it, its versions.
// Every change saves at once and makes a new version. After each one the page is drawn again from the server's answer.
import { h, icon, btn, time, bytes, plural } from '../dom.js';
import { api } from '../api.js';
import { pageHead, section, status, table, loading, errorBox, modal, field, toast, toastErr, confirmDialog, menuButton, checkbox } from '../ui.js';

// Calls on an organization's environment carry ?org= (the server scopes environments by it).
export const scopedApi = (org) => {
  const q = org ? { org } : {};
  return { // the paths of these three wrappers are the callers' (a Go test lists their lines)
    get: (p, query, o) => api.get(p, { ...query, ...q }, o),
    post: (p, b) => api.post(p, b, { query: q }), put: (p, b) => api.put(p, b, { query: q }),
    del: (p, query, o) => api.del(p, { ...query, ...q }, o),
  };
};
export const envVars = (txt = '') => txt.split('\n').map((l) => l.trim()).filter((l) => l && !l.startsWith('#') && l.includes('='));
// How many sandboxes run on an older version than the latest.
export const behind = (e) => (e.versions || []).filter((v) => v.versionNumber < (e.latestVersionNumber ?? e.versions.length)).reduce((s, v) => s + (v.sandboxCount || 0), 0);
// The name of a row that opens a dialog instead of a page.
export const nameButton = (label, onClick) => h('button.link.primary-cell', { type: 'button', style: { textAlign: 'left' }, onclick: onClick }, label);

// "Who can use this environment / profile": everyone in the organization, or only some members. save(access) stores it.
export function accessSection({ what, orgName, access, members, canEdit = true, save }) {
  const acc = access || { restricted: false, members: [] };
  const name = (id) => { const m = (members || []).find((x) => x.id === id); return m ? m.displayName || m.login : id; };
  const edit = () => {
    const pick = (restricted) => h('label.check', h('input', { type: 'radio', name: 'access', value: restricted ? 'only' : 'all', checked: acc.restricted === restricted }),
      h('div', h('div.t', restricted ? 'Only the people ticked below' : `Everyone in ${orgName}`), h('div.d', restricted ? 'Owners and admins can always use it.' : 'Every member, now and later.')));
    const radios = h('div.stack', { role: 'radiogroup', 'aria-label': `Who can use this ${what}` }, pick(false), pick(true));
    const list = h('div.checks', (members || []).filter((m) => !['owner', 'admin'].includes(m.role)).map((m) =>
      h('label.check', h('input', { type: 'checkbox', value: m.id, checked: acc.members.includes(m.id) }), h('div', h('div.t', m.displayName || m.login), h('div.d', `@${m.login} · ${m.role}`)))));
    const sync = () => { const only = radios.querySelector('input[value=only]').checked; list.querySelectorAll('input').forEach((i) => { i.disabled = !only; }); };
    radios.addEventListener('change', sync); sync();
    modal({ title: `Who can use this ${what}`, body: h('div.stack', { style: { gap: '16px' } }, radios, list.childElementCount ? list : h('p.small.faint', 'No other members yet.')),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', onClick: async () => {
        const restricted = radios.querySelector('input[value=only]').checked;
        await save({ restricted, members: restricted ? [...list.querySelectorAll('input:checked')].map((i) => i.value) : [] });
      } }] });
  };
  return section({ title: `Who can use this ${what}`, actions: canEdit ? btn('Change…', { size: 'sm', onClick: edit }) : null,
    body: h('p', acc.restricted ? `Owners and admins${acc.members.length ? `, and ${acc.members.map(name).join(', ')}` : ' only'}.` : `Everyone in ${orgName}.`) });
}

const PASS = [
  ['passSecrets', 'Variables and secret files', 'With the registry logins.'],
  ['passGithub', 'Repositories and git credentials', 'Clones the repositories and runs their setup.'],
  ['passSandboxCredentials', 'CrowdVM credentials', 'A key for this sandbox only, so the crowdvm CLI works inside it.'],
  ['passAgentsCredentials', 'AI credentials', 'Agents get the keys of the credential profile, or placeholders from the proxy.'],
  ['safeForThirdParties', 'Safe for third parties', 'Withholds all of the above. For sandboxes that other people control.'],
  ['proxyAiCredentials', 'AI credentials for third parties', 'When it is safe for third parties: placeholders only, the proxy adds the real key.'],
];

export default async function (ctx) {
  const id = ctx.params.id, org = ctx.query.get('org') || '';
  const eapi = scopedApi(org);
  const listUrl = `/environments${org ? `?org=${encodeURIComponent(org)}` : ''}`;
  const root = h('div', loading());
  ctx.root.append(root);
  let env = null, profiles = null, members = null, allVersions = false;

  async function load() {
    try {
      const r = await eapi.get(`/environments/${encodeURIComponent(env?.id || id)}`).catch(async (e) => {
        if (e.status !== 404 && e.status !== 405) throw e;
        const l = await eapi.get('/environments'); // servers without GET /environments/{id}
        const x = (l.environments || []).find((v) => v.id === id || v.name === id);
        if (!x) throw e;
        return { environment: x };
      });
      const next = r.environment || r;
      const owner = next.owner?.kind === 'org' ? next.owner.id : null;
      [profiles, members] = await Promise.all([
        profiles ?? api.get('/credential-profiles').then((x) => x.profiles || [], () => []),
        members ?? (owner ? api.get(`/orgs/${encodeURIComponent(owner)}/members`).then((x) => x.members || [], () => []) : []),
      ]);
      env = next;
      ctx.title(env.name);
      draw();
    } catch (e) {
      if (!env) return root.replaceChildren(errorBox(e.status === 404 ? new Error(`There is no environment ${id}, or you cannot see it.`) : e, load));
      toastErr(e); draw(); // keep what is shown, and put a control that did not save back to its old value
    }
  }
  const base = () => `/environments/${encodeURIComponent(env.id)}`;
  const act = (p, msg) => p.then(() => { if (msg) toast(msg); return load(); }, (e) => { toastErr(e); return load(); });
  const ask = async (title, desc, run) => { if (await confirmDialog({ title, desc, confirm: 'Remove', danger: true })) act(run()); };
  const rowMenu = (name, edit, remove) => ({ label: '', cls: 'act', render: (r) => menuButton([
    edit ? { label: 'Edit…', onClick: () => edit(r) } : null, '-', { label: 'Remove…', danger: true, onClick: () => remove(r) }], { title: `Actions for ${name(r)}` }) });

  function draw() {
    const latest = env.latestVersionNumber ?? env.versions?.length ?? 1, old = behind(env);
    const count = (env.versions || []).reduce((s, v) => s + (v.sandboxCount || 0), 0), changed = env.versions?.at(-1)?.createdAt;
    const eff = env.effective || {};
    const withheld = (k) => (eff[k] ?? (env[k] && !env.safeForThirdParties)) ? null : status('warn', 'not passed to sandboxes');
    // A list of things in the environment. count says so when sandboxes do not get them.
    const part = (title, pass, rows, add, hint, cols) => section({
      title, hint, count: rows.length ? withheld(pass) : null, actions: btn(`Add ${add[0]}…`, { size: 'sm', onClick: () => add[1]() }),
      body: rows.length ? table({ rows, cols }) : null });

    const flags = PASS.map(([k, t, d]) => {
      const off = env[k] && eff[k] === false && k !== 'proxyAiCredentials'; // the proxy only counts for third parties
      const c = checkbox(k, t, off ? [d, ' ', status('warn', 'withheld')] : d, !!env[k]);
      c.querySelector('input').addEventListener('change', (e) => act(eapi.put(base(), { [k]: e.target.checked })));
      return c;
    });
    const profile = h('select.select', { name: 'profile', onchange: (e) => act(eapi.put(base(), { credentialProfileId: e.target.value || null }), 'Credential profile saved') },
      h('option', { value: '' }, 'Default profile'),
      (profiles || []).map((p) => h('option', { value: p.id, selected: p.id === env.credentialProfileId }, `${p.name}${p.owner?.kind === 'org' ? ` · ${p.owner.name}` : ''}`)));

    const vars = envVars(env.envContents).map((l) => { const i = l.indexOf('='); return { k: l.slice(0, i).trim(), v: l.slice(i + 1) }; });
    const removeVar = (r) => ask(`Remove ${r.k}?`, null, () => eapi.del(`${base()}/vars/${encodeURIComponent(r.k)}`));
    const removeFile = (f) => ask(`Remove ${f.path}?`, null, () => eapi.del(`${base()}/secret-files`, { path: f.path }));
    const removeRepo = (r) => ask('Remove repository?', repoName(r), () => eapi.del(`${base()}/repos/${encodeURIComponent(r.databaseId)}`));
    const removeReg = (r) => ask(`Remove ${r.registry}?`, `Sandboxes no longer sign in to it as ${r.username}.`, () => eapi.put(base(), { registryLogins: env.registryLogins.filter((x) => x !== r) }));

    const envOrg = env.owner?.kind === 'org' ? ctx.session.orgs.find((o) => o.id === env.owner.id) || { name: 'the organization', role: '' } : null;
    const versions = [...(env.versions || [])].reverse(), shown = versions.filter((v, i) => allVersions || i < 5 || v.sandboxCount);

    const focus = root.contains(document.activeElement) ? document.activeElement.name : '';
    root.replaceChildren(...[
      pageHead({
        crumbs: [{ label: 'Environments', href: listUrl }], title: env.name,
        meta: [env.isDefault ? 'default environment' : null, `version ${latest}`, plural(count, 'sandbox', 'sandboxes'), changed ? ['changed ', time(changed)] : null],
        actions: menuButton([
          { label: 'Rename…', onClick: rename },
          !env.isDefault ? { label: 'Make default', onClick: () => act(eapi.put(base(), { isDefault: true }), `${env.name} is the default now`) } : null,
          '-', { label: 'Delete…', danger: true, disabled: env.isDefault, title: env.isDefault ? 'Make another environment the default first.' : null, onClick: remove },
        ], { kind: '', title: `More actions for ${env.name}` }),
      }),
      env.warning ? h('div.notice.warn', icon('alert'), h('div', env.warning)) : null,
      old ? h('div.notice', icon('refresh'), h('div.grow', `${plural(old, 'sandbox is', 'sandboxes are')} on an older version. An upgrade changes running sandboxes now and stopped ones when they resume.`), btn('Upgrade', { size: 'sm', onClick: upgrade })) : null,
      h('div', { style: { marginTop: '24px' } },
        section({ title: 'What sandboxes get', body: h('div.stack', { style: { gap: '16px' } }, h('div.fields', flags),
          h('div.form', field('Credential profile', profile, ['Which ', h('a', { href: '/ai' }, 'AI credentials'), ' agents get.']))) }),
        section({
          title: 'Variables', count: vars.length ? withheld('passSecrets') : null, hint: 'Set in commands, SSH sessions and agents.',
          actions: [btn('Edit as .env…', { size: 'sm', onClick: bulk }), btn('Add variable…', { size: 'sm', onClick: () => editVar() })],
          body: vars.length ? table({ rows: vars, cols: [
            { label: 'Key', render: (r) => nameButton(h('code', r.k), () => editVar(r)) },
            { label: 'Value', name: '', cls: 'wrap', render: secretValue },
            rowMenu((r) => r.k, editVar, removeVar),
          ] }) : null }),
        part('Secret files', 'passSecrets', env.secretFiles || [], ['secret file', editFile], 'Written on every start, readable only by the user. Paths are relative to /home/user.', [
          { label: 'Path', render: (f) => nameButton(h('code', f.path), () => editFile(f)) },
          { label: 'Size', cls: 'num', render: (f) => bytes(new Blob([f.contents || '']).size) },
          rowMenu((f) => f.path, editFile, removeFile),
        ]),
        part('Repositories', 'passGithub', env.selectedRepositories || [], ['repository', editRepo], 'Cloned into the home folder on the first start.', [
          { label: 'Repository', render: (r) => [nameButton(repoName(r), () => editRepo(r)), r.private ? h('span.sub', 'private') : null] },
          { label: 'Branch', cls: 'wrap', render: (r) => h('code.muted', r.baseBranch || 'main') },
          { label: 'Setup script', cls: 'wrap', render: (r) => (r.setupScript ? h('div', h('code.muted', { style: { overflowWrap: 'anywhere' } }, r.setupScript.trim().split('\n')[0]), r.setupBlocking ? h('span.sub', 'Agent prompts wait for it') : null) : null) },
          rowMenu(repoName, editRepo, removeRepo),
        ]),
        part('Registry logins', 'passSecrets', env.registryLogins || [], ['registry login', editRegistry], 'Docker signs in to these registries on every start.', [
          { label: 'Registry', render: (r) => h('code.primary-cell', r.registry) },
          { label: 'User', render: (r) => h('span.muted', r.username) },
          rowMenu((r) => r.registry, null, removeReg),
        ]),
        envOrg ? accessSection({ what: 'environment', orgName: envOrg.name, access: env.access, members, canEdit: ['owner', 'admin'].includes(envOrg.role),
          save: async (access) => { await eapi.put(base(), { access }); toast('Access saved'); load(); } }) : null,
        section({ title: 'Versions', hint: 'Every change makes a new version. A sandbox keeps its version until you upgrade it.', body: versions.length ? [table({
          rows: shown, cols: [
            { label: 'Version', render: (v) => h('span.primary-cell', `Version ${v.versionNumber}`) },
            { label: 'Created', render: (v) => h('span.muted', time(v.createdAt)) },
            { label: 'Sandboxes', cls: 'num', render: (v) => String(v.sandboxCount || 0) },
          ] }), shown.length < versions.length ? btn(`Show all ${versions.length}`, { size: 'sm', kind: 'ghost', onClick: () => { allVersions = true; draw(); } }) : null] : h('p.faint', 'No versions yet.') })),
    ].filter(Boolean));
    if (focus) root.querySelector(`[name="${focus}"]`)?.focus();
  }

  const repoName = (r) => r.fullName || r.url;
  // A value is hidden until you ask for it, and hidden again when the page is drawn again.
  function secretValue(r) {
    const text = h('code.muted', { style: { overflowWrap: 'anywhere' } }, '••••••••');
    const b = btn('', { size: 'sm', kind: 'ghost', ico: 'eye', title: `Show ${r.k}`, attrs: { 'aria-pressed': 'false' }, onClick: () => {
      const show = text.textContent.startsWith('•');
      text.textContent = show ? r.v : '••••••••'; b.setAttribute('aria-pressed', String(show));
    } });
    b.style.flex = 'none';
    return h('div.row', b, text);
  }

  function editVar(r) {
    const key = h('input.input.mono', { value: r?.k || '', placeholder: 'DATABASE_URL', disabled: !!r });
    const val = h('textarea.textarea.mono', { rows: 2, value: r?.v || '' });
    const m = modal({ title: r ? `Edit ${r.k}` : 'Add variable', submit: true, body: h('div.stack', field('Key', key), field('Value', val)),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', submit: true, onClick: async () => {
        if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(key.value)) throw new Error('Keys use letters, digits and _, and do not start with a digit.');
        await eapi.put(`${base()}/vars/${encodeURIComponent(key.value)}`, { value: val.value }); load();
      } }] });
    if (r) m.form.querySelector('textarea').focus();
  }
  function editFile(f) {
    const path = h('input.input.mono', { value: f?.path || '', placeholder: '.config/service-account.json', disabled: !!f });
    const contents = h('textarea.textarea.mono', { rows: 8, value: f?.contents || '' });
    modal({ title: f ? `Edit ${f.path}` : 'Add secret file', wide: true, body: h('div.stack', field('Path', path), field('Contents', contents)),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', onClick: async () => {
        if (!path.value.trim()) throw new Error('Enter a path.');
        await eapi.put(`${base()}/secret-files`, { path: path.value.trim(), contents: contents.value }); load();
      } }] });
    (f ? contents : path).focus();
  }
  // Repositories are saved as the full list (PUT repositories[]), which is the only way to set per-repo setup.
  const repoReq = (r) => ({ repositoryId: r.databaseId, baseBranch: r.baseBranch, setupScript: r.setupScript || '', setupBlocking: !!r.setupBlocking });
  function editRepo(r) {
    const url = h('input.input.mono', { placeholder: 'https://github.com/acme/web.git or acme/web', disabled: !!r, value: r ? repoName(r) : '' });
    const branch = h('input.input.mono', { placeholder: 'main', value: r?.baseBranch || '' });
    const setup = h('textarea.textarea.mono', { rows: 6, value: r?.setupScript || '', placeholder: 'npm ci\nnpm run build' });
    const blocking = checkbox('blocking', 'Agent prompts wait for this script', 'Until it has finished.', !!r?.setupBlocking);
    modal({ title: r ? `Edit ${repoName(r)}` : 'Add repository', wide: true, submit: true,
      body: h('div.stack', { style: { gap: '16px' } },
        field('Repository', url, r ? null : 'A clone URL, or owner/name of a repository your token can see. Private ones need a git host: add it on the Environments page.'),
        field('Branch', branch), field('Setup script', setup, 'Bash. Runs in the repository folder after the clone and on every start.'), blocking),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: r ? 'Save' : 'Add repository', kind: 'primary', submit: true, onClick: async () => {
        const rid = r ? r.databaseId : url.value.trim();
        if (!rid) throw new Error('Enter a repository.');
        const next = { repositoryId: rid, baseBranch: branch.value.trim() || undefined, setupScript: setup.value, setupBlocking: blocking.querySelector('input').checked };
        const list = (env.selectedRepositories || []).map(repoReq);
        const i = r ? list.findIndex((x) => x.repositoryId === r.databaseId) : -1;
        if (i >= 0) list[i] = next; else list.push(next);
        await eapi.put(base(), { repositories: list });
        toast(r ? 'Repository saved' : 'Repository added'); load();
      } }] });
  }
  function editRegistry() {
    const reg = h('input.input.mono', { placeholder: 'ghcr.io' }), user = h('input.input.mono', { autocomplete: 'off' }), pw = h('input.input.mono', { type: 'password', autocomplete: 'off' });
    modal({ title: 'Add registry login', submit: true, body: h('div.stack', field('Registry', reg, 'Host name. docker.io for Docker Hub.'), field('Username', user), field('Password or token', pw)),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Add', kind: 'primary', submit: true, onClick: async () => {
        if (!reg.value.trim() || !user.value.trim() || !pw.value) throw new Error('Fill in all three fields.');
        await eapi.put(base(), { registryLogins: [...(env.registryLogins || []), { registry: reg.value.trim(), username: user.value.trim(), password: pw.value }] }); load();
      } }] });
  }
  function bulk() {
    const ta = h('textarea.textarea.mono', { rows: 14, value: env.envContents || '', 'aria-label': 'Variables as .env' });
    modal({ title: 'Edit as .env', wide: true, desc: 'Replaces every variable. One KEY=value per line. A line that starts with # is a comment.', body: ta,
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', onClick: async () => { await eapi.put(base(), { envContents: ta.value }); load(); } }] });
    ta.focus();
  }
  function rename() {
    const name = h('input.input.mono', { value: env.name });
    modal({ title: 'Rename environment', submit: true, body: field('Name', name, 'Sandboxes that name it in --env must use the new name.'),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Rename', kind: 'primary', submit: true, onClick: async () => { await eapi.put(base(), { name: name.value.trim() }); load(); } }] });
  }
  async function upgrade() {
    try { const r = await eapi.post(`${base()}/upgrade`, {}); toast(`Upgraded ${plural(r.upgraded ?? 0, 'sandbox', 'sandboxes')}${r.failed ? `, ${r.failed} failed` : ''}`); load(); } catch (e) { toastErr(e); }
  }
  async function remove() {
    if (!(await confirmDialog({ title: `Delete ${env.name}?`, desc: 'Running sandboxes keep their copy. New sandboxes cannot use it.', confirm: 'Delete', danger: true, typeToConfirm: env.name }))) return;
    try { await eapi.del(base()); toast(`Deleted ${env.name}`); ctx.nav(listUrl); } catch (e) { toastErr(e); }
  }

  await load();
}
