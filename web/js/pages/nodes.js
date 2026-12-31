// Nodes: the machines that lend capacity. /nodes lists them, one row each.
// /nodes/{id} shows everything about one machine and holds its actions.
import { h, icon, btn, ago, time, every, patch, num, plural } from '../dom.js';
import { api, isMissing, errText } from '../api.js';
import { normalizeNode, sizeText } from '../sbx.js';
import { pageHead, section, facts, stats, status, stateChip, usage, table, searchBox, empty, loading, errorBox, segmented, modal, copyable, idText, menuButton, confirmDialog, toast, toastErr, field } from '../ui.js';

const gib = (mib) => Math.round((mib || 0) / 1024);
const pct = (u, t) => (t > 0 ? (u / t) * 100 : 0);
const ownerOf = (n) => (typeof n.owner === 'string' ? n.owner : n.owner?.displayName || n.owner?.login || n.owner?.name || n.ownerLogin || '');
const cardUse = (c) => (c.use === 'whole' ? 'one sandbox has it to itself' : c.use === 'shared' ? `shared by ${c.sandboxes}` : c.shareable ? 'free' : 'free, for one sandbox at a time')
  + (c.kept ? ', next for a sandbox waiting in line' : '');
const inGrace = (n) => !!n.evacuation && new Date(n.evacuation.deadline) > Date.now();
const hhmm = (t) => new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
const PAUSED = { owner: 'Paused by its owner', schedule: 'Outside its schedule', hold: 'On hold' };
const url = (n) => `/nodes/${encodeURIComponent(n.id)}`;
const ticks = (text) => text.split('`').map((t, i) => (i % 2 ? h('code', t) : t)); // `command` in a server message

// What is not normal about a node: [kind, text, why]. A healthy node has none.
function flags(n) {
  const ev = n.evacuation, grace = inGrace(n), up = n.update || {}, use = n.usage || {}, out = [];
  const run = ['On the machine, run ', h('code', up.command || 'crowdvm-node update'), '.'];
  if (!n.online) out.push(['off', `Offline${n.lastSeenAt ? `, last seen ${ago(n.lastSeenAt)}` : ''}`, 'The server cannot reach it. Sandboxes on it wait until it is back.']);
  if (up.state === 'outdated' || up.state === 'incompatible') out.push(['warn', `Update required${ev?.reason === 'outdated' && grace ? ` by ${hhmm(ev.deadline)}` : ''}`, up.message || ['This node misses a required update. ', run]]);
  else if (up.state === 'available') out.push(['', 'Update available', up.message || [`Version ${up.latest} is available. `, run]]);
  if (use.diskLimitGiB && (use.diskUsedGiB / use.diskLimitGiB >= 0.9 || (use.diskFreeGiB ?? 99) < 10)) out.push(['warn', 'Disk nearly full', `${num(use.diskUsedGiB || 0)} of ${num(use.diskLimitGiB)} GiB used. ${num(use.diskFreeGiB || 0)} GiB free on the drive.`]);
  if (ev && ev.reason !== 'outdated') out.push(['warn', grace ? `Evacuating until ${hhmm(ev.deadline)}` : 'Evacuating', grace ? 'At this time its sandboxes are stopped and moved to other nodes.' : 'Its sandboxes and their snapshots are moving to other nodes.']);
  if (n.disabled && !ev) out.push(['', 'Drained', 'Takes no new sandboxes. Running ones continue.']);
  if (n.paused || n.info.paused) out.push(['', PAUSED[n.pauseReason || n.info.pauseReason] || 'Paused', 'Takes no new sandboxes until its owner resumes it. Running ones continue.']);
  if (n.online && !n.info.benchmark.tier) out.push(['', 'No benchmark yet', 'It has not measured itself yet, so it has no tier.']);
  return out;
}

export default function (ctx) {
  const me = ctx.session.me || {};
  ctx.canManage = (n) => me.isAdmin || (n.ownerId || n.owner?.id) === me.id;
  return ctx.params.id ? detail(ctx) : list(ctx);
}

// ---------------- list ----------------
async function list(ctx) {
  ctx.title('Nodes');
  let nodes = null, filter = 'all', sort = 'attention', q = '';
  const summary = h('div'), filters = h('div'), rows = h('div', loading());
  const sortSel = h('select.select', { 'aria-label': 'Sort nodes', onchange: () => { sort = sortSel.value; draw(); } },
    [['attention', 'Problems first'], ['name', 'By name'], ['free', 'By free vCPU'], ['score', 'By benchmark score']].map(([v, l]) => h('option', { value: v }, l)));
  const toolbar = h('div.toolbar', searchBox('Filter by name, owner, label…', (v) => { q = v; draw(); }), filters, sortSel);
  ctx.root.append(
    pageHead({ title: 'Nodes', actions: btn('Add a machine', { kind: 'primary', onClick: addMachine, attrs: { 'data-create': '' } }) }),
    summary, toolbar, rows);

  function draw() {
    if (!nodes) return;
    const on = nodes.filter((n) => n.online);
    const sum = (f) => on.reduce((s, n) => s + (f(n) || 0), 0);
    const cap = (k) => sum((n) => n.info.capacity?.[k]), use = (k) => sum((n) => n.usage[k]);
    const gpus = sum((n) => n.gpus);
    ctx.setNavCount('/nodes', on.length);
    patch(summary, nodes, () => (nodes.length ? stats([
      { label: 'Online', value: on.length, of: nodes.length, hint: gpus ? plural(gpus, 'GPU') : null },
      { label: 'vCPU', value: use('vcpu'), of: cap('vcpu'), pct: pct(use('vcpu'), cap('vcpu')) },
      { label: 'Memory', value: gib(use('memoryMiB')), of: `${gib(cap('memoryMiB'))} GiB`, pct: pct(use('memoryMiB'), cap('memoryMiB')) },
      { label: 'Disk', value: num(use('diskUsedGiB')), of: `${num(use('diskLimitGiB'))} GiB`, pct: pct(use('diskUsedGiB'), use('diskLimitGiB')), warn: true },
      { label: 'Sandboxes', value: use('vms'), of: cap('maxSandboxes') || '∞' },
    ]) : null));
    toolbar.hidden = !nodes.length;
    patch(filters, [nodes.length, on.length, filter], () => segmented(
      [['all', 'All', nodes.length], ['online', 'Online', on.length], ['offline', 'Offline', nodes.length - on.length]], filter, (v) => { filter = v; draw(); }, 'Show'));

    let shown = nodes.filter((n) => filter === 'all' || (filter === 'online') === !!n.online);
    if (q) shown = shown.filter((n) => [n.name, n.id, ownerOf(n), n.owner?.login, n.info.os, n.info.benchmark.tier, n.info.benchmark.cpu?.model,
      ...(n.info.benchmark.gpus || []).map((g) => g.model), ...Object.entries(n.info.labels || {}).map(([k, v]) => `${k}=${v}`)]
      .some((s) => s && typeof s === 'string' && s.toLowerCase().includes(q)));
    const rank = (n) => (n.flags.some(([k]) => k === 'warn') ? 0 : n.online ? 1 : 2);
    const free = (n) => (n.info.capacity?.vcpu || 0) - (n.usage.vcpu || 0);
    const byName = (a, b) => (a.name || '').localeCompare(b.name || '');
    shown.sort((a, b) => (sort === 'attention' ? rank(a) - rank(b) : b.online - a.online)
      || (sort === 'free' ? free(b) - free(a) : sort === 'score' ? (b.info.benchmark.score || 0) - (a.info.benchmark.score || 0) : 0) || byName(a, b));

    patch(rows, { shown, n: nodes.length }, () => {
      if (!nodes.length) return empty({ title: 'No machines yet', text: 'A node is a Linux or Windows PC that runs sandboxes for the pool. Add the first one.', action: btn('Add a machine', { kind: 'primary', onClick: addMachine }) });
      const cell = (n, el) => (n.online ? el : null);
      return table({
        rows: shown, onRow: (n) => ctx.nav(url(n)), rowLabel: (n) => `${n.name}, ${n.online ? 'online' : 'offline'}`,
        emptyEl: empty({ title: 'No matches', text: 'No node matches this filter.' }),
        cols: [
          { label: 'Name', render: (n) => [h('a.primary-cell', { href: url(n) }, n.name || n.id), h('span.sub', ownerOf(n) || n.id)] },
          { label: 'Status', name: '', cls: 'wrap', render: (n) => (n.flags.length ? h('div.flags', n.flags.map(([k, t]) => status(k, t))) : null) },
          { label: 'vCPU', render: (n) => cell(n, usage(n.usage.vcpu, n.info.capacity?.vcpu, '', 'vCPU')) },
          { label: 'Memory', render: (n) => cell(n, usage(gib(n.usage.memoryMiB), gib(n.info.capacity?.memoryMiB), 'GiB', 'Memory')) },
          { label: 'Disk', render: (n) => cell(n, n.usage.diskLimitGiB ? usage(n.usage.diskUsedGiB, n.usage.diskLimitGiB, 'GiB', 'Disk', true) : null) },
          { label: 'Sandboxes', cls: 'num', render: (n) => cell(n, [num(n.usage.vms || 0), h('span.faint', ` / ${n.info.capacity?.maxSandboxes ?? '∞'}`)]) },
        ],
      });
    });
  }

  async function load() {
    try {
      const r = await api.get('/nodes', undefined, { signal: ctx.signal });
      nodes = (r.nodes || []).map(normalizeNode);
      for (const n of nodes) n.flags = flags(n).map(([k, t]) => [k, t]);
      draw();
    } catch (e) { if (e.name !== 'AbortError' && !nodes) rows.replaceChildren(errorBox(e, load)); }
  }

  await load();
  every(10000, load, ctx.signal);
}

async function addMachine() {
  const tokenBox = h('div', loading('Creating a join token…'));
  modal({
    title: 'Add a machine', wide: true,
    desc: 'Any Linux or Windows PC on this LAN or tailnet. It hosts sandboxes within the limits its owner sets.',
    body: h('ol.stack', { style: { margin: 0, paddingLeft: '20px' } },
      h('li', 'Install ', h('code', 'crowdvm-node'), ' and QEMU on the machine (KVM on Linux, WHPX on Windows).'),
      h('li', 'Join it to this server:', tokenBox),
      h('li', 'It asks how much disk space CrowdVM may use. Change this and the other limits later with ', h('code', 'crowdvm-node open'), '.'),
      h('li', 'It appears here after a few seconds and measures itself.')),
    actions: [{ label: 'Done', kind: 'primary', onClick: () => true }],
  });
  const note = (t) => h('p.small.faint', { style: { marginTop: '4px' } }, t);
  try {
    const r = await api.post('/join-tokens', { name: 'dashboard' });
    tokenBox.replaceChildren(copyable(r.command || `crowdvm-node join --server ${location.origin} --token ${r.token}`, { secret: true }),
      note(r.expiresAt ? `The token works until ${new Date(r.expiresAt).toLocaleString()}.` : 'Keep the token private.'));
  } catch (e) {
    tokenBox.replaceChildren(copyable(`crowdvm-node join --server ${location.origin} --token <join token>`),
      note(isMissing(e) || e.status === 403 ? 'Only server admins create join tokens here. Ask one for a token.' : errText(e)));
  }
}

// ---------------- one node ----------------
async function detail(ctx) {
  const id = ctx.params.id;
  const head = h('div'), body = h('div', loading());
  ctx.root.append(head, body);
  let n = null, mine = [];

  async function load() {
    const [d, sbs] = await Promise.all([api.get(`/nodes/${encodeURIComponent(id)}`, undefined, { signal: ctx.signal }),
      api.get('/sandboxes', { limit: 200 }, { signal: ctx.signal }).catch(() => ({}))]);
    n = normalizeNode(d.node || d);
    mine = (sbs.sandboxes || []).filter((sb) => (sb.node?.id || sb.nodeId) === n.id && sb.state !== 'archived');
    ctx.title(n.name);
    draw();
  }
  const update = (bodyJSON, msg) => api.patch(`/nodes/${encodeURIComponent(id)}`, bodyJSON).then(() => { toast(msg); load(); }, toastErr);

  function draw() {
    const info = n.info, b = info.benchmark, cap = info.capacity || {}, use = n.usage, manage = ctx.canManage(n);
    const ev = n.evacuation, fl = flags(n);
    patch(head, [n, manage], () => [
      pageHead({
        crumbs: [{ label: 'Nodes', href: '/nodes' }], title: n.name || n.id,
        meta: [ownerOf(n) && `${ownerOf(n)}’s machine`, `${info.os || '?'}/${info.arch || '?'}`, info.version && `v${info.version}`],
        actions: manage ? [
          ev ? null : n.disabled ? btn('Resume scheduling', { onClick: () => update({ disabled: false }, `${n.name} takes new sandboxes again`) })
            : btn('Drain', { title: 'Take no new sandboxes', onClick: () => update({ disabled: true }, `${n.name} takes no new sandboxes`) }),
          ev ? null : btn('Evacuate…', { onClick: evacuate }),
          menuButton([
            { label: 'Rename…', onClick: () => edit('name') }, { label: 'Labels…', onClick: () => edit('labels') },
            '-', { label: 'Remove from the pool…', danger: true, onClick: remove },
          ], { kind: '', title: `More actions for ${n.name}` }),
        ] : null,
      }),
      fl.length ? h('div', { style: { marginBottom: '32px' } }, facts(fl.map(([k, t, why]) => [status(k, t), [h('span', typeof why === 'string' ? ticks(why) : why),
        k === 'warn' && ev && ev.reason !== 'outdated' && inGrace(n) && manage && t.startsWith('Evacuating') ? btn('Cancel', { size: 'sm', title: 'Cancel the evacuation. The node stays drained.', onClick: cancelEvacuation }) : null]]))) : null,
    ]);

    // A node that passes GPUs through lends only those; the benchmark also lists devices like a BMC's VGA.
    const cards = n.gpuCards || [], gpus = b.gpus || [], virt = b.virtualization || {}, cats = b.categories || {};
    const k = (v) => `${num(v / 1000, v < 10000 ? 1 : 0)}k`;
    const bench = [
      ['CPU', cats.cpu, b.cpu && [b.cpu.model, `${b.cpu.cores} cores, ${b.cpu.threads} threads`, `score ${k(b.cpu.singleScore)} single, ${k(b.cpu.multiScore)} multi`]],
      ['Memory', cats.memory, b.memory && [`${gib(b.memory.totalMiB)} GiB`, b.memory.bandwidthMBps && `${num(b.memory.bandwidthMBps / 1000, 1)} GB/s`]],
      ['Disk', cats.disk, b.disk && [`read ${num(b.disk.readMBps)} MB/s`, `write ${num(b.disk.writeMBps)} MB/s`,
        b.disk.sustainedWriteMBps ? `sustains ${num(b.disk.sustainedWriteMBps)} MB/s` : b.disk.syncWriteP99Ms ? `flush ${num(b.disk.syncWriteP99Ms, 1)} ms` : null]],
      ['Network', cats.network, b.network && [`${num(b.network.downMbps)} Mbps down`, `${num(b.network.upMbps)} Mbps up`, `${num(b.network.latencyMs, 1)} ms`, b.network.via]],
      info.sharedGpu || !cards.some((c) => c.shareable) ? ['Shared GPU', info.sharedGpu ? '' : 'none', info.sharedGpu && [info.sharedGpu.model, info.sharedGpu.vulkan ? 'Vulkan and OpenGL' : 'OpenGL']] : null,
      ['GPU', gpus.length || cards.length ? cats.gpu : 'none', cards.length ? cards.map((c) => `${c.model} (${cardUse(c)})`) : gpus.length ? gpus.map((g) => `${g.model}${g.vramMiB ? ` (${gib(g.vramMiB)} GiB)` : ''}`) : null],
    ].filter(Boolean);
    patch(body, [n, mine, manage], () => [
      section({ title: 'In use', body: n.online ? stats([
        { label: 'vCPU', value: use.vcpu || 0, of: cap.vcpu || 0, pct: pct(use.vcpu, cap.vcpu) },
        { label: 'Memory', value: gib(use.memoryMiB), of: `${gib(cap.memoryMiB)} GiB`, pct: pct(use.memoryMiB, cap.memoryMiB) },
        use.diskLimitGiB ? { label: 'Disk', value: num(use.diskUsedGiB || 0), of: `${num(use.diskLimitGiB)} GiB`, pct: pct(use.diskUsedGiB, use.diskLimitGiB), warn: true, hint: `${num(use.diskFreeGiB || 0)} GiB free on the drive` } : null,
        { label: 'Sandboxes', value: use.vms || 0, of: cap.maxSandboxes ?? '∞' },
      ]) : h('p.faint', 'Not known while the node is offline.') }),
      section({ title: 'Your sandboxes here', count: mine.length || null, body: mine.length ? table({
        rows: mine, onRow: (sb) => ctx.nav(`/sandboxes/${sb.id}`),
        cols: [
          { label: 'Name', render: (sb) => h('a.primary-cell', { href: `/sandboxes/${sb.id}` }, sb.name || sb.id) },
          { label: 'State', render: (sb) => stateChip(sb.state) },
          { label: 'Size', render: (sb) => h('span.muted', sizeText(sb)) },
        ] }) : h('p.faint', 'None.') }),
      section({ title: 'Benchmark', count: b.tier ? `score ${num(b.score)}, ${b.tier} tier${b.ranAt ? `, measured ${ago(b.ranAt)}` : ''}` : null,
        body: b.tier ? table({ rows: bench, cols: [
          { label: 'Part', render: (r) => h('span.primary-cell', r[0]) },
          { label: 'Level', render: (r) => r[1] || h('span.faint', '—') },
          { label: 'Measured', cls: 'wrap', render: (r) => (r[2] ? h('span.muted', r[2].filter(Boolean).join(' · ')) : null) },
        ] }) : h('p.faint', 'Not measured yet.') }),
      section({ title: 'Machine', hint: manage ? ['To pause it or change its limits and schedule, run ', h('code', 'crowdvm-node open'), ' on the machine.'] : null, body: facts([
        ['Owner', ownerOf(n) || null],
        ['System', `${info.os || '?'}/${info.arch || '?'}`],
        ['Virtualization', info.driver === 'process' ? 'process driver (no isolation)' : [virt.accel?.toUpperCase(), virt.nested && 'nested virtualization'].filter(Boolean).join(', ') || null],
        ['Version', info.version ? `v${info.version}` : null],
        ['Labels', Object.keys(info.labels || {}).length ? h('span.tags', Object.entries(info.labels).map(([key, v]) => h('span.tag', `${key}=${v}`))) : null],
        ['Direct ports', info.directHost ? [h('code', info.directHost), h('span.faint', 'publishes LAN ports of its sandboxes')] : null],
        ['Address', n.remoteAddr ? h('code', n.remoteAddr) : null],
        ['Earned', n.earnedCredits != null ? `${num(n.earnedCredits, 1)} credits` : null],
        [n.online ? 'Connected' : 'Last seen', (n.online ? n.connectedAt : n.lastSeenAt) ? time(n.online ? n.connectedAt : n.lastSeenAt) : null],
        ['ID', idText(n.id)],
      ]) }),
    ]);
  }

  function edit(what) {
    const input = what === 'name' ? h('input.input', { value: n.name || '' })
      : h('textarea.textarea.mono', { rows: 4, value: Object.entries(n.labels || n.info.labels || {}).map(([k, v]) => `${k}=${v}`).join('\n'), placeholder: 'room=lab\ngpu=rtx' });
    modal({ title: what === 'name' ? `Rename ${n.name}` : `Labels of ${n.name}`, submit: true,
      body: field(what === 'name' ? 'Name' : 'Labels', input, what === 'name' ? null : 'One key=value per line. A sandbox can ask for a node with a label.'),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', submit: what === 'name', onClick: async () => {
        if (what === 'name') { if (!input.value.trim()) throw new Error('Enter a name.'); await api.patch(`/nodes/${encodeURIComponent(id)}`, { name: input.value.trim() }); }
        else {
          const m = {};
          for (const l of input.value.split('\n').map((x) => x.trim()).filter(Boolean)) { const i = l.indexOf('='); if (i < 1) throw new Error(`Not key=value: ${l}`); m[l.slice(0, i).trim()] = l.slice(i + 1).trim(); }
          await api.patch(`/nodes/${encodeURIComponent(id)}`, { labels: m });
        }
        toast('Saved'); load();
      } }] });
  }
  // Evacuate: drain now; when the grace period ends, stop the sandboxes (their disks are saved) and resume them on other nodes.
  function evacuate() {
    let grace = 600;
    const lost = n.noSnapshotSandboxes || 0;
    modal({
      title: `Evacuate ${n.name}?`,
      desc: 'Use this to take the machine back. It takes no new sandboxes from now on. When the time below ends, each sandbox still on it is stopped with its disk saved, then resumed on another node. Running processes end. The owners get a notice now.',
      body: h('div.stack',
        field('Stop the sandboxes', segmented([[0, 'Now'], [600, 'In 10 min'], [3600, 'In 1 hour']], grace, (v) => { grace = v; }, 'Grace period')),
        lost ? h('div.notice.warn', icon('alert'), h('div', `${plural(lost, 'sandbox', 'sandboxes')} ${lost === 1 ? 'has' : 'have'} snapshots off and cannot move: ${lost === 1 ? 'it is' : 'they are'} erased.`)) : null),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Evacuate', kind: 'danger solid', onClick: async () => {
        await api.post(`/nodes/${encodeURIComponent(id)}/evacuate`, { graceSec: grace });
        toast(grace ? `${n.name} is evacuating` : `Moving the sandboxes off ${n.name}`); load();
      } }],
    });
  }
  function cancelEvacuation() {
    api.del(`/nodes/${encodeURIComponent(id)}/evacuate`).then(() => { toast(`Evacuation of ${n.name} cancelled. It stays drained.`); load(); }, toastErr);
  }
  async function remove() {
    const count = n.usage.vms || n.sandboxes || 0, busy = count > 0;
    if (busy && !n.evacuation) {
      let next = null;
      await new Promise((resolve) => modal({
        title: `Remove ${n.name}?`,
        desc: `It still runs ${plural(count, 'sandbox', 'sandboxes')}. Evacuate first: they are stopped with their disks saved and resumed on other nodes. If you remove it now, they are rebuilt on other nodes from their last snapshot and lose the changes since then.`,
        actions: [{ label: 'Cancel', onClick: () => true },
          { label: 'Remove anyway…', kind: 'danger', onClick: () => { next = 'remove'; } },
          { label: 'Evacuate first…', kind: 'primary', submit: true, onClick: () => { next = 'evacuate'; } }],
        onClose: resolve,
      }));
      if (next === 'evacuate') return evacuate();
      if (next !== 'remove') return;
    }
    if (!(await confirmDialog({ title: `Remove ${n.name}?`, danger: true, confirm: 'Remove', typeToConfirm: busy ? n.name : undefined,
      desc: busy ? 'It still runs sandboxes. They are rebuilt on other nodes from their last snapshot. Changes since then are lost.' : 'It disconnects. To come back it must join again with a new token.' }))) return;
    const del = (force) => api.del(`/nodes/${encodeURIComponent(id)}`, force ? { force: 'true' } : undefined);
    const done = () => { toast(`Removed ${n.name}`); ctx.nav('/nodes'); };
    try { await del(busy); done(); } catch (e) {
      // Snapshots only this node holds (not uploaded yet): wait, or lose them.
      if (e.code !== 'node_holds_snapshots' && e.code !== 'node_busy') return toastErr(e);
      const snaps = e.details?.snapshots || 0;
      if (!(await confirmDialog({ title: `Remove ${n.name} anyway?`, danger: true, confirm: 'Remove anyway',
        desc: e.code === 'node_busy' ? e.message : `${snaps ? plural(snaps, 'snapshot', 'snapshots') : 'Some snapshots'} exist only on this node and are still uploading. Wait a few minutes and try again. If you remove it now they are lost: their sandboxes go back to an older snapshot or cannot be restored.` }))) return;
      try { await del(true); done(); } catch (e2) { toastErr(e2); }
    }
  }

  try { await load(); } catch (e) {
    if (e.name !== 'AbortError') body.replaceChildren(errorBox(e.status === 404 ? new Error(`There is no node ${id}, or you cannot see it.`) : e));
    return;
  }
  every(10000, load, ctx.signal);
}
