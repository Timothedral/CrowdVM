// Environments: what new sandboxes get. The list, and the git hosts whose private repositories they can clone.
import { h, btn, time, plural } from '../dom.js';
import { api, isMissing } from '../api.js';
import { pageHead, section, table, empty, loading, errorBox, modal, field, toast, toastErr, confirmDialog, menuButton } from '../ui.js';
import { scopedApi, envVars, behind } from './environment.js';

export default async function (ctx) {
  ctx.title('Environments');
  // The viewed organization's environments (listed with ?org=), or your personal ones.
  const view = ctx.session.view;
  const org = view?.type === 'org' ? view.id : '';
  const eapi = scopedApi(org);
  const qs = org ? `?org=${encodeURIComponent(org)}` : '';
  const list = h('div', loading()), hosts = h('div', { style: { marginTop: '32px' } });
  ctx.root.append(pageHead({ title: 'Environments', actions: btn('New environment', { kind: 'primary', onClick: create, attrs: { 'data-create': '' } }) }), list, hosts);

  function create() {
    const name = h('input.input.mono', { placeholder: 'customer-demos', maxlength: 64, autocomplete: 'off' });
    modal({ title: 'New environment', submit: true, body: field('Name', name, 'Letters, digits, dot, dash or underscore.'),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Create', kind: 'primary', submit: true, onClick: async () => {
        if (!/^[a-zA-Z0-9._-]{1,64}$/.test(name.value)) throw new Error('Use letters, digits, dot, dash or underscore (max 64).');
        const r = await eapi.post('/environments', { name: name.value });
        toast(`Created ${name.value}`);
        const e = r.environment || (r.environments || []).find((x) => x.name === name.value);
        if (e?.id) ctx.nav(`/environments/${e.id}${qs}`); else load();
      } }] });
  }

  const contents = (e) => [[envVars(e.envContents), 'variable'], [e.secretFiles, 'file'], [e.selectedRepositories, 'repository', 'repositories'], [e.registryLogins, 'registry login']]
    .filter(([l]) => l?.length).map(([l, one, many]) => plural(l.length, one, many)).join(' · ');

  async function load() {
    try {
      const r = await eapi.get('/environments', undefined, { signal: ctx.signal });
      const rows = (r.environments || []).sort((a, b) => !!b.warning - !!a.warning || !!b.isDefault - !!a.isDefault || a.name.localeCompare(b.name));
      list.replaceChildren(table({
        rows, onRow: (e) => ctx.nav(`/environments/${e.id}${qs}`), rowLabel: (e) => e.name,
        emptyEl: empty({ title: 'No environments yet', text: 'An environment holds the variables, secret files and repositories that new sandboxes get.', action: btn('New environment', { kind: 'primary', onClick: create }) }),
        cols: [
          { label: 'Name', render: (e) => [h('a.primary-cell', { href: `/environments/${e.id}${qs}` }, e.name),
            e.isDefault ? h('span.sub', 'Used when a sandbox names no environment') : null,
            e.warning ? h('span.sub.warn', e.warning) : e.safeForThirdParties ? h('span.sub', 'Safe for third parties') : null] },
          { label: 'Contents', cls: 'wrap', render: (e) => h('span.muted', contents(e) || 'empty') },
          { label: 'Changed', render: (e) => h('span.muted', time(e.versions?.at(-1)?.createdAt || e.updatedAt)) },
          { label: 'Version', cls: 'num', render: (e) => String(e.latestVersionNumber ?? e.versions?.length ?? 1) },
          { label: 'Sandboxes', cls: 'num', render: (e) => [String((e.versions || []).reduce((s, v) => s + (v.sandboxCount || 0), 0)), behind(e) ? h('span.sub', `${behind(e)} on an older version`) : null] },
        ],
      }));
    } catch (e) { if (e.name !== 'AbortError') list.replaceChildren(errorBox(e, load)); }
  }

  // ---------------- git hosts ----------------
  async function loadHosts() {
    try {
      const sources = (await api.get('/repos/sources', undefined, { signal: ctx.signal })).sources || [];
      hosts.replaceChildren(section({
        title: 'Git hosts', actions: btn('Add git host…', { size: 'sm', onClick: addHost }),
        hint: 'Private repositories on these hosts are cloned with your access token. Public ones need none.',
        body: sources.length ? table({ rows: sources, cols: [
          { label: 'Host', render: (g) => [h('span.primary-cell', g.name), h('span.sub', g.baseUrl)] },
          { label: 'Kind', render: (g) => h('span.muted', KINDS[g.kind]?.[0] || g.kind) },
          { label: 'Token', render: (g) => h('code.muted', g.token || '••••') },
          { label: 'Added', render: (g) => h('span.muted', time(g.createdAt)) },
          { label: '', cls: 'act', render: (g) => menuButton([{ label: 'Remove…', danger: true, onClick: () => removeHost(g) }], { title: `Actions for ${g.name}` }) },
        ] }) : null,
      }));
    } catch (e) { if (e.name !== 'AbortError') hosts.replaceChildren(isMissing(e) ? '' : errorBox(e, loadHosts)); }
  }
  const KINDS = { github: ['GitHub', 'https://github.com'], gitlab: ['GitLab', 'https://gitlab.com'], gitea: ['Gitea or Forgejo', 'https://git.lan'], git: ['Other (git over HTTPS)', 'https://git.lan'] };
  async function removeHost(g) {
    if (!(await confirmDialog({ title: `Remove ${g.name}?`, desc: 'New clones of its private repositories fail until you add a token again.', confirm: 'Remove', danger: true }))) return;
    try { await api.del(`/repos/sources/${encodeURIComponent(g.id)}`); toast('Git host removed'); loadHosts(); } catch (e) { toastErr(e); }
  }
  function addHost() {
    const kind = h('select.select', Object.entries(KINDS).map(([v, [l]]) => h('option', { value: v }, l)));
    const baseUrl = h('input.input.mono', { type: 'url', placeholder: KINDS.github[1] });
    const name = h('input.input', { placeholder: 'Optional' });
    const token = h('input.input.mono', { type: 'password', autocomplete: 'off', spellcheck: 'false' });
    kind.addEventListener('change', () => { baseUrl.placeholder = KINDS[kind.value][1]; });
    modal({ title: 'Add git host', submit: true, desc: 'The token is stored encrypted and only used to clone and list repositories.',
      body: h('div.fields', field('Kind', kind), field('Name', name), field('URL', baseUrl, 'Leave empty for github.com or gitlab.com.', { full: true }), field('Access token', token, 'A personal access token with read access to the repositories.', { full: true })),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Add', kind: 'primary', submit: true, onClick: async () => {
        if (!token.value.trim()) throw new Error('Paste an access token.');
        if (!baseUrl.value.trim() && (kind.value === 'gitea' || kind.value === 'git')) throw new Error('Enter the URL of the git host.');
        await api.post('/repos/sources', { kind: kind.value, name: name.value.trim() || undefined, baseUrl: baseUrl.value.trim() || undefined, token: token.value.trim() });
        toast('Git host added'); loadHosts();
      } }] });
  }

  await Promise.all([load(), loadHosts()]);
}
