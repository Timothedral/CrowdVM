// Sandboxes: the home page. Problems first, then what runs, then what is stopped.
import { h, btn, every, patch, ago, num } from '../dom.js';
import { api } from '../api.js';
import { pageHead, table, stateChip, status, menuButton, empty, loading, errorBox, segmented, searchBox, copyable, isStopped, isLive, isBusy, toast, toastErr } from '../ui.js';
import { createSandboxDialog, sandboxMenu, sizeText, nodeNames, nodeOf, shareText, sbAccess, problem } from '../sbx.js';

export default async function (ctx) {
  ctx.title('Sandboxes');
  let filter = ctx.query.get('filter') || 'all', type = '', q = '', data = null, err = null, names = {};
  const create = () => createSandboxDialog(ctx);
  const typeSel = h('select.select', { 'aria-label': 'Size', onchange: () => { type = typeSel.value; draw(); } },
    [['', 'All sizes'], ['small', 'Small'], ['default', 'Default'], ['large', 'Large'], ['xlarge', 'XLarge']].map(([v, l]) => h('option', { value: v }, l)));
  const ask = h('div'), blocked = h('div'), filters = h('div'), body = h('div', loading());
  const toolbar = h('div.toolbar', searchBox('Filter by name, id, node, label…', (v) => { q = v; draw(); }), filters, typeSel);
  ctx.root.append(
    pageHead({ title: 'Sandboxes', actions: h('button.btn.primary', { type: 'button', 'data-create': '', onclick: create }, 'New sandbox', h('span.kbd.hide-sm', 'C')) }),
    ask, blocked,
    toolbar, body);

  const rank = (sb) => (problem(sb) ? 0 : isBusy(sb.state) ? 1 : isStopped(sb.state) ? 3 : 2);
  const match = (sb) => {
    if (filter === 'live' && isStopped(sb.state)) return false;
    if (filter === 'stopped' && !isStopped(sb.state)) return false;
    if (type && (sb.type || 'default') !== type) return false;
    return !q || [sb.name, sb.id, sb.environment, nodeOf(sb, names)?.name, sb.createdBy, ...Object.entries(sb.labels || {}).map(([k, v]) => `${k}=${v}`)]
      .some((s) => s && String(s).toLowerCase().includes(q));
  };

  function draw() {
    if (err && !data) return body.replaceChildren(errorBox(err, load));
    if (!data) return;
    const stopped = data.filter((sb) => isStopped(sb.state)).length;
    toolbar.hidden = !data.length;
    patch(filters, [data.length, stopped, filter], () => segmented(
      [['all', 'All', data.length], ['live', 'Running', data.length - stopped], ['stopped', 'Stopped', stopped]], filter,
      (v) => { filter = v; history.replaceState(null, '', v === 'all' ? '/sandboxes' : `/sandboxes?filter=${v}`); draw(); }, 'Show'));
    const rows = data.filter(match).sort((a, b) => rank(a) - rank(b) || String(b.createdAt).localeCompare(String(a.createdAt)));
    patch(body, { rows, n: data.length, names: Object.keys(names).length }, () => {
      if (!data.length) {
        return empty({ title: 'No sandboxes yet', text: 'A sandbox is an Ubuntu machine on a node of your pool. Stop it and its disk is kept. Create one here or with the CLI.',
          action: [btn('New sandbox', { kind: 'primary', onClick: create }), h('div', { style: { width: 'min(300px, 80vw)' } }, copyable('crowdvm create --ttl 1h'))] });
      }
      return table({
        rows, onRow: (sb) => ctx.nav(`/sandboxes/${sb.id}`), rowLabel: (sb) => `${sb.name}, ${sb.state}`,
        emptyEl: empty({ title: 'No matches', text: 'No sandbox matches this filter.' }),
        cols: [
          { label: 'Name', render: (sb) => {
            const p = problem(sb), who = sbAccess(sb) !== 'owner' && sb.createdBy ? `by ${sb.createdBy}` : null;
            return [h('a.primary-cell', { href: `/sandboxes/${sb.id}` }, sb.name || sb.id),
              h('span.sub', h('code', sb.id), [who, shareText(sb)].filter(Boolean).map((t) => ` · ${t}`)),
              p ? h('span.sub', { class: p[0] }, p[1]) : null];
          } },
          { label: 'State', name: '', render: (sb) => [sb.health === 'degraded' ? status('warn', 'degraded', sb.state) : stateChip(sb.state),
            isStopped(sb.state) && sb.stoppedAt ? h('span.faint', ` ${ago(sb.stoppedAt)}`) : null] },
          { label: 'Node', render: (sb) => { const n = !isStopped(sb.state) && nodeOf(sb, names); return n ? h('a', { href: `/nodes/${encodeURIComponent(n.id)}` }, n.name) : null; } },
          { label: 'Size', cls: 'hide-sm nowrap', render: (sb) => [sb.type || '', h('span.faint', ` · ${sizeText(sb)}`)] },
          { label: 'Stops', cls: 'nowrap', render: (sb) => (!isLive(sb.state) ? null : sb.archiveAfter ? h('span', { title: new Date(sb.archiveAfter).toLocaleString() }, ago(sb.archiveAfter)) : h('span.faint', 'never')) },
          { label: 'Labels', cls: 'hide-md wrap', render: (sb) => (Object.keys(sb.labels || {}).length ? h('span.tags', Object.entries(sb.labels).slice(0, 3).map(([k, v]) => h('span.tag', `${k}=${v}`))) : null) },
          { label: h('span', { title: 'Credits spent this month' }, 'Credits'), name: 'Credits', cls: 'num hide-lg', render: (sb) => (sb.cost ? h('span', { title: `Since ${new Date(sb.cost.since).toLocaleDateString()}` }, num(sb.cost.credits, 2)) : null) },
          { label: h('span.sr-only', 'Actions'), cls: 'act', render: (sb) => menuButton(() => sandboxMenu(ctx, sb, load), { title: `Actions for ${sb.name}` }) },
        ],
      });
    });
  }

  async function load() {
    try {
      const r = await api.get('/sandboxes', { limit: 200, include: 'cost' }, { signal: ctx.signal });
      data = r.sandboxes || []; err = null;
      if (data.some((sb) => sb.nodeId && !sb.node)) names = await nodeNames();
      ctx.setNavCount('/sandboxes', data.filter((sb) => isLive(sb.state)).length);
    } catch (e) { if (e.name === 'AbortError') return; err = e; }
    draw();
  }

  // First run: ask once who uses these sandboxes (account useCase). "platform" makes the default
  // environment safe for other people: it passes none of the owner's secrets.
  api.get('/account-settings').then((st) => {
    if (st.onboarded !== false) return;
    const answer = (useCase) => api.patch('/account-settings', { useCase }).then(() => {
      ask.replaceChildren(); toast(useCase === 'platform' ? 'New sandboxes get none of your secrets, repositories or keys' : 'New sandboxes get the secrets, repositories and keys of your environment');
    }, toastErr);
    ask.replaceChildren(h('div.notice', { style: { alignItems: 'center', flexWrap: 'wrap' } },
      h('div', { style: { flex: '1 1 260px' } }, h('b', 'Who will use your sandboxes? '), 'If other people use them (customers, students, the public), new sandboxes get none of your variables, repositories or AI keys. You can change this later for each environment.'),
      h('div.row', btn('Only me or my team', { size: 'sm', kind: 'primary', onClick: () => answer('own') }), btn('Other people too', { size: 'sm', onClick: () => answer('platform') }))));
  }).catch(() => {});

  api.get('/limits').then((l) => {
    if (l && l.canStart === false) blocked.replaceChildren(h('div.notice.warn',
      h('div', h('b', 'You cannot start sandboxes now. '), l.startBlockedReason || l.blockedReason || 'Your credit balance or your limits do not allow it.', ' ', h('a', { href: '/credits' }, 'Credits'))));
  }).catch(() => {});

  await load();
  every(4000, load, ctx.signal);
  if (ctx.query.get('new') === '1') create();
}
