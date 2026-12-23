// AI credentials: which provider accounts the coding agents use (per profile), and the agent defaults, proxy and usage of all profiles.
import { h, icon, btn, num, ago } from '../dom.js';
import { api, isMissing } from '../api.js';
import { pageHead, section, stats, table, loading, errorBox, modal, field, toast, toastErr, confirmDialog, empty, menuButton } from '../ui.js';
import { accessSection } from './environment.js';

// Labels for the server's credential catalog (GET /credential-profiles → credentials): name, what uses it or how to get it, placeholder.
const NAMES = {
  'anthropic-api-key': ['Anthropic', 'Claude Code, OpenCode', 'sk-ant-…'], 'openai-api-key': ['OpenAI', 'Codex, OpenCode', 'sk-…'],
  'openrouter-api-key': ['OpenRouter', 'OpenCode and others', 'sk-or-…'], 'llmgateway-api-key': ['LLM Gateway', '', ''],
  'deepseek-api-key': ['DeepSeek', '', 'sk-…'], 'moonshot-api-key': ['Moonshot (Kimi)', '', 'sk-…'], 'mistral-api-key': ['Mistral', '', ''],
  'xai-api-key': ['xAI', '', 'xai-…'], 'opencode-api-key': ['OpenCode Zen', '', ''],
  'claude-subscription': ['Claude subscription', 'Paste the token from `claude setup-token`.', 'sk-ant-oat…'],
  'chatgpt-subscription': ['ChatGPT subscription', 'Paste ~/.codex/auth.json (after `codex login`) or an access token.', '{"tokens": …}'],
  'kimi-subscription': ['Kimi Code subscription', 'Paste the Kimi Code access token.', ''],
  'mistral-vibe-subscription': ['Mistral Vibe subscription', 'Paste the Vibe API key.', ''],
  'grok-subscription': ['SuperGrok subscription', 'Paste the Grok access token.', ''],
  'claude-bedrock': ['Claude on Amazon Bedrock', 'Region, then a Bedrock API key (ABSK…) or IAM access keys.', 'ABSK… or secret access key'],
  'codex-bedrock': ['Codex on Amazon Bedrock', 'Region, then a Bedrock API key (ABSK…) or IAM access keys.', 'ABSK… or secret access key'],
};
const KINDS = { 'api-key': ['API keys', 'API key'], 'sign-in': ['Subscriptions', 'Subscription'], bedrock: ['Amazon Bedrock', 'Bedrock'] };
const FALLBACK = Object.keys(NAMES).map((id) => ({ id, kind: id.endsWith('-api-key') ? 'api-key' : id.endsWith('-bedrock') ? 'bedrock' : 'sign-in' }));
const nameOf = (id) => NAMES[id]?.[0] || id;
const compact = (n) => (n == null ? '—' : Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 }).format(n));

export default async function (ctx) {
  ctx.title('AI credentials');
  const head = h('div'), root = h('div', loading());
  ctx.root.append(head, root);
  let profiles = null, prof = null, pid = null, catalog = FALLBACK, last = null;
  const members = {}; // org id → members, for "Who can use this profile"
  drawHead();

  async function load() {
    try {
      const [p, proxy, usage, envs, st, cat] = await Promise.allSettled([api.get('/credential-profiles'), api.get('/ai-proxy'), api.get('/ai-usage', { days: 30 }), api.get('/environments'),
        api.get('/account-settings'), api.get('/provider-models')]);
      if (p.status === 'rejected') throw p.reason;
      profiles = p.value.profiles || [];
      if (p.value.credentials?.length) catalog = p.value.credentials;
      prof = profiles.find((x) => x.id === pid) || profiles.find((x) => x.isDefault) || profiles[0] || null;
      pid = prof?.id;
      const org = prof?.owner;
      if (org?.kind === 'org' && !members[org.id]) members[org.id] = await api.get(`/orgs/${encodeURIComponent(org.id)}/members`).then((x) => x.members || [], () => []);
      last = {
        proxy: proxy.value, proxyErr: proxy.reason, usage: usage.value,
        blocking: (envs.value?.environments || []).filter((e) => !(e.effective?.passAgentsCredentials ?? e.passAgentsCredentials)),
        defaults: st.value && cat.value ? { settings: st.value.agentDefaults || {}, providers: cat.value.providers || [] } : null,
      };
      draw();
    } catch (e) { if (!last) root.replaceChildren(errorBox(e, load)); else { toastErr(e); draw(); } }
  }
  // Run a change, say so, and draw what the server has now: a control that did not save goes back.
  const act = (p, msg) => p.then(() => { if (msg) toast(msg); return load(); }, (e) => { toastErr(e); return load(); });
  const canManage = () => prof?.canManage !== false;
  const label = (p) => `${p.name}${p.isDefault && p.name !== 'default' ? ' (default)' : ''}${p.owner?.kind === 'org' ? ` · ${p.owner.name}` : ''}`;

  function drawHead() {
    const pbase = prof ? `/credential-profiles/${encodeURIComponent(prof.id)}` : '';
    head.replaceChildren(pageHead({ title: 'AI credentials', actions: [
      prof && canManage() ? btn('Add credential', { kind: 'primary', onClick: () => setKey(pbase), attrs: { 'data-create': '' } }) : null,
      menuButton([
        { label: 'New profile…', onClick: newProfile },
        prof && !prof.isDefault && canManage() ? { label: `Make ${prof.name} the default`, onClick: () => act(api.put(pbase, { isDefault: true }), `${prof.name} is the default now`) } : null,
        '-', prof && !prof.isDefault && canManage() ? { label: `Delete ${prof.name}…`, danger: true, onClick: async () => {
          if (await confirmDialog({ title: `Delete profile ${prof.name}?`, desc: 'Its keys are deleted. Environments that use it get none of them.', confirm: 'Delete', danger: true })) act(api.del(pbase), 'Profile deleted');
        } } : null,
      ], { kind: '', title: 'Profile actions' })] }));
  }

  function draw() {
    const { proxy, proxyErr, usage, blocking, defaults } = last;
    const pbase = prof ? `/credential-profiles/${encodeURIComponent(prof.id)}` : '';
    const custom = prof?.customApis || [], own = catalog.filter((c) => connected(c.id));
    const focus = root.contains(document.activeElement) ? document.activeElement.name : '';
    drawHead();
    root.replaceChildren(...[
      blocking.length ? h('div.notice', icon('info'), h('div', 'Agents get none of these keys in sandboxes of ',
        blocking.map((e, i) => [i ? ', ' : '', h('a', { href: `/environments/${encodeURIComponent(e.id)}` }, e.name)]), `. ${blocking.length === 1 ? 'This environment does' : 'These environments do'} not pass AI credentials.`)) : null,
      profiles.length > 1 ? h('div.toolbar', h('label', { for: 'profile' }, 'Profile'), h('select.select#profile', { name: 'profile', onchange: (e) => { pid = e.target.value; load(); } },
        profiles.map((p) => h('option', { value: p.id, selected: p.id === pid }, label(p))))) : null,
      !prof ? empty({ title: 'No credential profile yet', text: 'A profile holds the provider keys that agents in your sandboxes use.', action: btn('New profile…', { kind: 'primary', onClick: newProfile }) }) : h('div',
        section({ title: 'Providers', count: own.length || null, body: !own.length ? empty({ title: 'No provider connected yet', text: 'Add an API key or a subscription, for example Claude or ChatGPT. Agents in your sandboxes then use it.',
          action: canManage() ? btn('Add credential', { kind: 'primary', onClick: () => setKey(pbase) }) : null }) : table({ rows: own, cols: [
          { label: 'Name', render: (c) => [h('span.primary-cell', nameOf(c.id)), c.kind === 'api-key' && NAMES[c.id]?.[1] ? h('span.sub', `For ${NAMES[c.id][1]}`) : null] },
          { label: 'Type', render: (c) => h('span.muted', KINDS[c.kind]?.[1] || c.kind) },
          { label: 'Account', cls: 'wrap', render: (c) => { const l = accounts(c.id), a = l.find((x) => x.active); return a ? [h('code', { style: { overflowWrap: 'anywhere' } }, a.label), l.length > 1 ? h('span.sub', `${l.length - 1} more saved`) : null] : null; } },
          { label: '', cls: 'act', render: (c) => (canManage() ? menuButton(() => credMenu(pbase, c), { title: `Actions for ${nameOf(c.id)}` }) : null) },
        ] }) }),
        section({ title: 'Custom APIs', actions: canManage() ? btn('Add custom API…', { size: 'sm', onClick: () => customApi(pbase) }) : null,
          hint: ['Any other API key. Sandboxes get it as ', h('code', 'NAME'), ' and ', h('code', 'NAME_BASE_URL'), '.'],
          body: custom.length ? table({ rows: custom, cols: [
            { label: 'Variable', render: (n) => h('code.primary-cell', n) },
            { label: '', cls: 'act', render: (n) => (canManage() ? menuButton([{ label: 'Remove…', danger: true, onClick: async () => {
              if (await confirmDialog({ title: `Remove ${n}?`, desc: 'Sandboxes with this profile no longer get it.', confirm: 'Remove', danger: true })) act(api.del(`${pbase}/custom-apis/${encodeURIComponent(n)}`), 'Removed');
            } }], { title: `Actions for ${n}` }) : null) },
          ] }) : null }),
        prof.owner?.kind === 'org' ? accessSection({ what: 'profile', orgName: prof.owner.name || 'the organization', access: prof.access, members: members[prof.owner.id], canEdit: canManage(),
          save: async (access) => { await api.put(pbase, { access }); toast('Access saved'); load(); } }) : null),
      h('div', { style: { marginTop: '32px' } },
        defaults ? defaultsSection(defaults) : null,
        section({ title: 'Credentials proxy', count: proxy?.enabled && proxy.enabledAt ? `on since ${ago(proxy.enabledAt)}` : null, body: proxy ? h('div.form',
          check('proxy', 'Keep real keys out of sandboxes', 'Sandboxes get placeholders. The server adds the real key to each request, so you can block one sandbox without new keys.', !!proxy.enabled, false,
            (on) => act(api.put('/ai-proxy', { enabled: on }), `Proxy ${on ? 'on' : 'off'}`)),
          proxy.proxyUrl ? h('div.field', h('span.label', 'Proxy URL'), h('code', { style: { overflowWrap: 'anywhere' } }, proxy.proxyUrl)) : null)
          : h('p.faint', proxyErr && !isMissing(proxyErr) ? 'The server did not answer. Load the page again.' : 'Not available on this server.') }),
        usageSection(usage)),
    ].filter(Boolean));
    if (focus) root.querySelector(`[name="${focus}"]`)?.focus();
  }

  const connected = (id) => (prof?.connected || []).includes(id);
  const accounts = (id) => prof?.accounts?.[id] || [];
  const check = (name, title, desc, on, disabled, onChange) => h('label.check', h('input', { type: 'checkbox', name, checked: on, disabled, onchange: (e) => onChange(e.target.checked) }), h('div', h('div.t', title), h('div.d', desc)));

  // Replace, switch between saved accounts, forget one, or remove the credential.
  function credMenu(pbase, c) {
    const list = accounts(c.id), named = (x) => x.label || x.id;
    return [
      { label: 'Replace…', onClick: () => setKey(pbase, c) },
      ...(list.length < 2 ? [] : ['-', { header: 'Account to use' },
        ...list.map((x) => ({ label: named(x), checked: !!x.active, onClick: () => !x.active && act(api.put(`${pbase}/accounts/${c.id}/${encodeURIComponent(x.id)}/active`, {}), `Using ${named(x)}`) }))]),
      '-',
      ...(list.length < 2 ? [] : list.filter((x) => !x.active).map((x) => ({ label: `Forget ${named(x)}…`, danger: true, onClick: async () => {
        if (await confirmDialog({ title: `Forget ${named(x)}?`, desc: `The saved ${nameOf(c.id)} account is deleted.`, confirm: 'Forget', danger: true })) act(api.del(`${pbase}/accounts/${c.id}/${encodeURIComponent(x.id)}`));
      } }))),
      { label: 'Remove…', danger: true, onClick: async () => {
        if (await confirmDialog({ title: `Remove ${nameOf(c.id)}?`, desc: 'Removes every saved account of it. Agents in sandboxes using this profile lose access at their next request.', confirm: 'Remove', danger: true })) act(api.del(`${pbase}/keys/${c.id}`), 'Removed');
      } },
    ];
  }

  // Default harness, model and fast mode for prompts that name none (PATCH /account-settings).
  function defaultsSection({ settings, providers }) {
    const save = (agentDefaults, msg) => act(api.patch('/account-settings', { agentDefaults }), msg);
    const prov = providers.find((x) => x.provider === settings.provider);
    const shown = prov || providers.find((x) => x.provider === 'claude') || providers[0];
    const model = shown?.models?.find((m) => m.id === (settings.model || shown.defaultModel));
    return section({ title: 'Agent defaults', hint: 'For prompts that name no agent or model.', body: h('div.form', h('div.fields',
      field('Agent', h('select.select', { name: 'agent', onchange: (e) => save({ provider: e.target.value || null }, 'Default agent saved') },
        h('option', { value: '' }, `Automatic${shown && !prov ? ` (${shown.name || shown.provider})` : ''}`),
        providers.map((x) => h('option', { value: x.provider, selected: x.provider === settings.provider }, `${x.name || x.provider}${x.configured ? '' : ' · no key'}`)))),
      field('Model', h('select.select', { name: 'model', onchange: (e) => save({ model: e.target.value || null }, 'Default model saved') },
        h('option', { value: '' }, `Agent’s default${shown?.defaultModel ? ` (${shown.defaultModel})` : ''}`),
        (shown?.models || []).map((m) => h('option', { value: m.id, selected: m.id === settings.model }, m.name || m.id))))),
    check('fast', 'Fast mode', model && !model.fastMode ? `${model.name || model.id} has no fast mode.` : 'Faster output where the model supports it.', !!settings.fast, !!model && !model.fastMode,
      (on) => save({ fast: on }, `Fast mode ${on ? 'on' : 'off'}`))) });
  }

  function usageSection(usage) {
    const t = usage?.totals, top = [...(usage?.sandboxes || [])].sort((a, b) => (b.totals?.requests || 0) - (a.totals?.requests || 0)).slice(0, 5);
    return section({ title: 'Usage', count: 'last 30 days, through the proxy', body: t ? [
      stats([
        { label: 'Requests', value: num(t.requests), hint: t.errors ? `${num(t.errors)} failed` : null },
        { label: 'Input tokens', value: compact(t.inputTokens) }, { label: 'Output tokens', value: compact(t.outputTokens) },
      ]),
      top.length ? h('div', { style: { marginTop: '16px' } }, table({ rows: top, cols: [
        { label: 'Busiest sandboxes', render: (s) => h('a.primary-cell', { href: `/sandboxes/${s.sandboxId}` }, s.name || s.sandboxId) },
        { label: 'Requests', cls: 'num', render: (s) => num(s.totals?.requests) },
      ] })) : null] : h('p.faint', 'No requests through the proxy yet.') });
  }

  // Set or replace a credential. Without c the dialog asks for the provider first.
  function setKey(pbase, c) {
    const pick = c ? null : h('select.select', Object.entries(KINDS).map(([kind, [group]]) => { const l = catalog.filter((x) => x.kind === kind); return l.length ? h('optgroup', { label: group }, l.map((x) => h('option', { value: x.id }, nameOf(x.id)))) : null; }));
    const label = h('input.input', { placeholder: 'work account', maxlength: 64 });
    const form = h('div.stack', { style: { gap: '16px' } });
    let v, region, akid, stok, keep;
    function draw() {
      const [name, hint, ph] = NAMES[c.id] || [c.id, '', ''], isKey = c.kind === 'api-key', bedrock = c.kind === 'bedrock';
      const text = (opts) => h('input.input.mono', { autocomplete: 'off', spellcheck: 'false', ...opts });
      v = c.id === 'chatgpt-subscription' ? h('textarea.textarea.mono', { rows: 5, placeholder: ph, spellcheck: 'false' }) : text({ type: 'password', placeholder: ph });
      region = bedrock ? text({ placeholder: 'us-east-1' }) : null;
      akid = bedrock ? text({ placeholder: 'AKIA…' }) : null;
      stok = bedrock ? text({ type: 'password' }) : null;
      keep = h('input', { type: 'checkbox' });
      form.replaceChildren(...[
        pick ? field('Provider', pick) : null,
        region ? field('Region', region) : null,
        field(isKey ? 'Key' : 'Token', v, [isKey ? null : [hint.split('`').map((t, i) => (i % 2 ? h('code', t) : t)), ' '], c.getUrl ? h('a', { href: c.getUrl, target: '_blank', rel: 'noopener' }, isKey ? 'Get a key ↗' : `About ${name} ↗`) : null]),
        akid ? field('Access key id', akid, 'Only for IAM access keys: the token above is then the secret access key. Leave empty for a Bedrock API key.') : null,
        stok ? field('Session token', stok, 'Optional, for temporary IAM credentials.') : null,
        field('Label', label, 'Optional. Tells saved accounts apart.'),
        connected(c.id) ? h('label.check', keep, h('div', h('div.t', 'Keep the current one as a backup account'), h('div.d', 'Switch back to it later without pasting it again.'))) : null,
      ].filter(Boolean));
    }
    const cred = () => catalog.find((x) => x.id === pick.value);
    if (pick) { pick.value = (catalog.find((x) => !connected(x.id)) || catalog[0]).id; c = cred(); pick.addEventListener('change', () => { c = cred(); draw(); pick.focus(); }); }
    draw();
    modal({ title: pick ? 'Add credential' : `Replace ${nameOf(c.id)}`, submit: true, desc: 'Stored encrypted on the server. It is never shown again.', body: form,
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', submit: true, onClick: async () => {
        const isKey = c.kind === 'api-key';
        if (region && !region.value.trim()) throw new Error('Enter the Bedrock region.');
        if (!v.value.trim()) throw new Error(isKey ? 'Paste the key.' : 'Paste the token.');
        await api.put(`${pbase}/${isKey ? 'keys' : 'sign-ins'}/${c.id}`, { value: v.value.trim(), keepCurrent: keep.checked || undefined, label: label.value.trim() || undefined, region: region?.value.trim() || undefined,
          accessKeyId: akid?.value.trim() || undefined, sessionToken: stok?.value.trim() || undefined });
        toast(`${nameOf(c.id)} saved`); load();
      } }] });
  }
  function customApi(pbase) {
    const n = h('input.input.mono', { placeholder: 'ACME_API_KEY' });
    const url = h('input.input.mono', { placeholder: 'https://api.acme.dev' });
    const v = h('input.input.mono', { type: 'password', autocomplete: 'off' });
    modal({ title: 'Add custom API', submit: true, body: h('div.stack', field('Variable name', n), field('Base URL', url), field('Secret', v)),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', submit: true, onClick: async () => {
        if (!/^[A-Z_][A-Z0-9_]*$/.test(n.value)) throw new Error('Use an UPPER_SNAKE_CASE variable name.');
        await api.put(`${pbase}/custom-apis/${n.value}`, { value: v.value, baseUrl: url.value.trim() }); load();
      } }] });
  }
  function newProfile() {
    const n = h('input.input', { placeholder: 'team-claude' });
    const copyFrom = h('select.select', h('option', { value: '' }, 'Start empty'), (profiles || []).map((p) => h('option', { value: p.id }, `Copy ${p.name}`)));
    const orgs = ctx.session.orgs.filter((o) => o.type === 'org');
    const owner = orgs.length ? h('select.select', h('option', { value: '' }, 'Personal'), orgs.map((o) => h('option', { value: o.id, selected: o.id === ctx.session.view?.id }, o.name))) : null;
    modal({ title: 'New credential profile', submit: true, desc: 'Environments can use different profiles, for example a team key for the sandboxes of an organization.',
      body: h('div.stack', field('Name', n), field('Start from', copyFrom), owner ? field('Owner', owner) : null),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Create', kind: 'primary', submit: true, onClick: async () => {
        const r = await api.post('/credential-profiles', { name: n.value.trim(), copyFrom: copyFrom.value || undefined, org: owner?.value || undefined });
        pid = r.profile?.id || pid; load();
      } }] });
  }

  await load();
}
