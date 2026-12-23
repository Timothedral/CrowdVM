// One sandbox: head, actions, tabs. The overview is here; the other tab bodies are js/tabs/*.js.
import { h, icon, btn, time, every, patch, ago, duration, num, bytes } from '../dom.js';
import { api } from '../api.js';
import { pageHead, section, facts, stats, stateChip, menuButton, loading, errorBox, tabs, copyable, idText, isLive, isStopped, isBusy } from '../ui.js';
import { sandboxMenu, stopSandbox, resumeDialog, forkDialog, extendDialog, sizeText, nodeNames, nodeOf, sbAccess, CREATOR_ONLY, shareText, problem } from '../sbx.js';

const TABS = [['', 'Overview'], ['console', 'Console'], ['files', 'Files'], ['agent', 'Agent'], ['desktop', 'Desktop'], ['metrics', 'Metrics'], ['snapshots', 'Snapshots'], ['ports', 'Public URLs']];

export default async function (ctx) {
  const id = ctx.params.id, tab = ctx.params.tab || '';
  const base = `/sandboxes/${id}`;
  if (!TABS.some(([k]) => k === tab)) return ctx.nav(base, { replace: true });
  let sb = null, names = {};

  const head = h('div');
  const body = h('div', loading());
  ctx.root.append(head, tabs(TABS, tab, base), body);
  ctx.wide(tab === 'desktop');

  async function load() {
    const r = await api.get(`/sandboxes/${id}`, undefined, { signal: ctx.signal });
    sb = r.sandbox || r;
    if (sb.nodeId && !sb.node) names = await nodeNames();
    ctx.title(sb.name);
    drawHead();
    return sb;
  }

  function drawHead() {
    patch(head, [sb, Object.keys(names).length], () => {
      const live = isLive(sb.state), stopped = isStopped(sb.state), acc = sbAccess(sb), p = problem(sb);
      const node = !stopped && nodeOf(sb, names);
      const reload = (ok) => ok && load();
      return [
        pageHead({
          crumbs: [{ label: 'Sandboxes', href: '/sandboxes' }],
          title: [sb.name || sb.id, stateChip(sb.state)],
          meta: [idText(sb.id), node && ['on ', h('a', { href: `/nodes/${encodeURIComponent(node.id)}` }, node.name)], sb.type,
            live ? (sb.archiveAfter ? `stops ${ago(sb.archiveAfter)}` : 'never stops') : stopped && sb.stoppedAt ? `stopped ${ago(sb.stoppedAt)}` : null,
            acc !== 'owner' && sb.createdBy ? `by ${sb.createdBy}` : null, shareText(sb)],
          actions: [
            live && acc !== 'view' ? h('a.btn', { href: `${base}/desktop` }, 'Desktop') : null,
            live || isBusy(sb.state) ? btn('Stop', { onClick: () => stopSandbox(sb).then(reload) }) : null,
            (stopped || sb.state === 'error') && acc !== 'view' ? btn('Resume', { kind: 'primary', onClick: () => resumeDialog(sb).then(reload) }) : null,
            btn('Fork', { title: acc === 'owner' ? null : CREATOR_ONLY, disabled: acc !== 'owner', onClick: () => forkDialog(ctx, sb) }),
            menuButton(() => sandboxMenu(ctx, sb, (deleted) => (deleted === true ? ctx.nav('/sandboxes') : load())), { kind: '' }),
          ],
        }),
        p ? h('div.notice', { class: p[0] }, icon('alert'), h('div', p[1], sb.health === 'degraded' && sb.degradedSince ? ` Since ${ago(sb.degradedSince)}.` : '')) : null,
        sb.error && stopped ? h('div.notice.err', icon('alert'), h('div', h('b', 'Stopped: '), sb.error)) : null,
        sb.hydrated === false && sb.hydration ? h('div.notice', h('span.spinner'), h('div', 'Restoring files from the snapshot', sb.hydration.percent != null ? ` (${sb.hydration.percent}%)` : '', '. You can use the sandbox already.')) : null,
      ];
    });
  }

  try { await load(); } catch (e) {
    if (e.name === 'AbortError') return;
    body.replaceChildren(errorBox(e.status === 404 ? new Error(`There is no sandbox ${id}, or you cannot see it.`) : e));
    return;
  }
  const sbListeners = [];
  every(tab === '' ? 3000 : 6000, () => load().then(() => sbListeners.forEach((f) => f(sb))), ctx.signal);
  const tctx = { ...ctx, id, get sb() { return sb; }, reload: load, onSandbox: (f) => sbListeners.push(f) };

  if (tab === '') return overview(tctx, body);
  const mod = await import(`../tabs/${tab}.js`);
  if (ctx.signal.aborted) return;
  body.replaceChildren();
  await mod.default(tctx, body);
}

// ---------------- overview ----------------
async function overview(ctx, body) {
  const sb = ctx.sb;
  const details = h('div'), usage = h('div'), procs = h('div'), cmds = h('div');
  const names = await nodeNames();

  const drawDetails = (sb) => patch(details, sb, () => {
    const node = !isStopped(sb.state) && nodeOf(sb, names), live = isLive(sb.state);
    return section({ title: 'Details', body: facts([
      ['Size', [sb.type || '—', h('span.faint', `${sizeText(sb)} · ${sb.billingMultiplier ?? '?'}× credits`)]],
      ['Node', node ? [h('a', { href: `/nodes/${encodeURIComponent(node.id)}` }, node.name), node.tier ? h('span.faint', `${node.tier} tier`) : null]
        : h('span.faint', isStopped(sb.state) ? 'None while stopped. Resume picks one.' : '—')],
      ['Environment', sb.environment ? [h('a', { href: '/environments' }, sb.environment), sb.environmentVersion ? h('span.faint', `version ${sb.environmentVersion}`) : null] : h('span.faint', 'none')],
      ['Auto-stop', [live && sb.archiveAfter ? [ago(sb.archiveAfter), h('span.faint', `${duration(sb.ttlSeconds)} after each start`)] : h('span.faint', sb.ttlSeconds == null ? 'off' : `after ${duration(sb.ttlSeconds)}`),
        live && sbAccess(sb) === 'owner' ? h('button.link', { type: 'button', onclick: () => extendDialog(sb).then((ok) => ok && ctx.reload()) }, 'Change') : null]],
      ['Last snapshot', [sb.snapshotCompletedAt ? time(sb.snapshotCompletedAt) : sb.lastSnapshotStatus === 'queued' ? null : h('span.faint', 'none yet'),
        sb.lastSnapshotStatus === 'queued' ? h('span.faint', 'newest one only on its node')
          : sb.lastSnapshotStatus && sb.lastSnapshotStatus !== 'completed' ? stateChip(sb.lastSnapshotStatus === 'in_progress' ? 'saving' : sb.lastSnapshotStatus) : null]],
      ['Setup script', sb.setupStatus ? [stateChip(sb.setupStatus), sb.setupError ? h('code', sb.setupError) : null] : null],
      ['Created', [time(sb.createdAt), sb.createdBy ? h('span.faint', `by ${sb.createdBy}`) : null]],
      ['Visibility', sb.visibility ? [sb.visibility, sb.access && sb.access !== 'owner' ? h('span.faint', `you can ${sb.access}`) : null] : null],
      ['Labels', Object.keys(sb.labels || {}).length ? h('span.tags', Object.entries(sb.labels).map(([k, v]) => h('span.tag', `${k}=${v}`))) : null],
      ['Last reboot', sb.lastReboot ? [time(sb.lastReboot.at), h('span.faint', sb.lastReboot.reason)] : null],
    ]) });
  });
  drawDetails(sb);
  ctx.onSandbox(drawDetails);

  const cmd = (label, text) => h('div.field', h('span.label', label), copyable(text));
  body.replaceChildren(h('div.grid.side',
    h('div.stack.loose', details, section({ title: 'Connect', hint: 'From your computer, with the crowdvm CLI signed in to this server.', body: h('div.form',
      cmd('SSH', `crowdvm ssh ${sb.id}`),
      cmd('Run a command', `crowdvm exec ${sb.id} -- uname -a`),
      cmd('Use the API', `curl -H "Authorization: Bearer $CROWDVM_API_KEY" ${location.origin}/api/v1/sandboxes/${sb.id}`),
      sb.sshEndpoint ? cmd('Direct SSH on the LAN', `ssh -p ${sb.sshEndpoint.split(':').pop()} user@${sb.sshEndpoint.split(':')[0]}`) : null) })),
    h('div.stack.loose', usage, procs, cmds)));

  // A teammate's private sandbox (view access) answers 403 for processes and history: do not ask.
  const priv = sbAccess(sb) === 'view';
  const loadSide = async () => {
    const [u, p, c] = await Promise.allSettled([
      api.get(`/sandboxes/${sb.id}/usage`),
      isLive(ctx.sb.state) && !priv ? api.get(`/sandboxes/${sb.id}/processes`) : Promise.reject(new Error(priv ? 'private' : 'stopped')),
      priv ? Promise.reject(new Error('private')) : api.get(`/sandboxes/${sb.id}/command-history`, { limit: 6 }),
    ]);
    patch(usage, u.value || null, (x) => section({ title: 'Usage', count: 'since it was created', body: x ? stats([
      { label: 'Machine time', value: duration(x.seconds / (x.billingMultiplier || 1)) },
      { label: 'Credits', value: num(x.credits ?? x.seconds / 3600, 2), hint: `${x.billingMultiplier}× rate${x.running ? ', counting' : ''}` },
    ]) : h('p.faint', 'No usage data.') }));
    const cut = (text) => h('code.truncate', { style: { display: 'block', maxWidth: '180px' }, title: text }, text);
    patch(procs, p.value || (p.reason?.message === 'stopped' ? 'stopped' : null), (x) => section({
      title: 'Top processes', count: x?.live === false ? `sampled ${ago(x.sampledAt)}` : x?.total ? `of ${x.total}` : null,
      body: x === 'stopped' ? h('p.faint', 'Not running.') : !x ? h('p.faint', 'Not available.')
        : h('div.table-wrap', h('table.t', h('thead', h('tr', h('th', 'Command'), h('th.num', 'CPU'), h('th.num', 'Memory'))),
          h('tbody', (x.processes || []).slice(0, 6).map((pr) => h('tr', h('td', cut(pr.command)), h('td.num', `${num(pr.cpuPercent, 1)}%`), h('td.num', bytes((pr.memoryMB || 0) * 1048576, 0))))))),
    }));
    patch(cmds, c.value?.commands || null, (list) => section({
      title: 'Recent commands', actions: h('a', { href: `/sandboxes/${sb.id}/console` }, 'Console'),
      body: priv ? h('p.faint', 'Private to its creator.') : !list?.length ? h('p.faint', 'No commands yet.') : h('div.table-wrap', h('table.t', h('tbody', list.map((cm) => h('tr',
        h('td', cut(cm.command), h('span.sub', ago(cm.startedAt))),
        h('td.num', cm.status === 'exited' ? (cm.exitCode === 0 ? h('span.faint', 'exit 0') : h('span.chip.err', `exit ${cm.exitCode}`)) : stateChip(cm.status === 'running' ? 'running' : cm.status, cm.status))))))),
    }));
  };
  loadSide().catch(() => {});
  every(5000, loadSide, ctx.signal);
}
