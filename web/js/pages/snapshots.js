// Saved snapshots (named templates) and their share codes.
import { h, btn, bytes, time, ago, every, patch } from '../dom.js';
import { api } from '../api.js';
import { pageHead, table, stateChip, menuButton, empty, loading, errorBox, modal, toast, toastErr, confirmDialog, secretDialog, copyable, searchBox } from '../ui.js';
import { createSandboxDialog } from '../sbx.js';
import { browse } from '../tabs/snapshots.js';

export default async function (ctx) {
  ctx.title('Snapshots');
  let data = null, allowance = null, q = '';
  const sel = new Set();
  const head = h('div'), body = h('div', loading());
  const bulk = h('div.row.wrap', { role: 'status' });
  const toolbar = h('div.toolbar', searchBox('Filter by name or sandbox…', (v) => { q = v; draw(); }), bulk);
  ctx.root.append(head, toolbar, body);

  const deploy = (s) => createSandboxDialog(ctx, { from: s.name, type: s.type });
  const shown = () => (data || []).filter((s) => !q || [s.name, s.sourceSandboxId].some((x) => x?.toLowerCase().includes(q)));
  const pick = (names, on) => { names.forEach((n) => (on ? sel.add(n) : sel.delete(n))); sync(); };
  const allNames = () => shown().map((s) => s.name);

  // The boxes and the "selected" bar follow the selection.
  function sync() {
    const names = allNames(), n = names.filter((x) => sel.has(x)).length;
    body.querySelectorAll('input[data-snap]').forEach((c) => { c.checked = sel.has(c.dataset.snap); });
    const all = body.querySelector('input[data-all]');
    if (all) { all.checked = n > 0 && n === names.length; all.indeterminate = n > 0 && n < names.length; }
    patch(bulk, [sel.size, n < names.length], () => (sel.size ? [h('span.muted', `${sel.size} selected`),
      btn('Delete…', { kind: 'danger', onClick: removeSelected }),
      n < names.length ? btn('Select all', { kind: 'ghost', onClick: () => pick(allNames(), true) }) : null,
      btn('Clear', { kind: 'ghost', onClick: () => pick([...sel], false) })] : []));
  }

  function draw() {
    const a = allowance;
    patch(head, [a?.used, a?.included, a?.orgName], () => pageHead({
      title: 'Snapshots',
      meta: a?.included ? [`${a.used} of ${a.included} included snapshots used${a.orgName ? ` in ${a.orgName}` : ''}`] : null,
      actions: btn('Use a share code…', { onClick: () => createSandboxDialog(ctx, { code: true }) }),
    }));
    if (!data) return;
    toolbar.hidden = !data.length;
    const rank = (s) => (s.error || s.status === 'failed' || s.status === 'error' ? 0 : s.status === 'ready' ? 2 : 1);
    const rows = shown().sort((x, y) => rank(x) - rank(y) || String(y.createdAt).localeCompare(String(x.createdAt)));
    patch(body, [rows, data.length], () => (!data.length
      ? empty({ title: 'No saved snapshots', text: 'A saved snapshot is the disk of a sandbox under a name. New sandboxes can start from it. Pick “Save as snapshot” in the menu of a sandbox, or use the CLI.',
        action: h('div', { style: { width: 'min(440px, 80vw)' } }, copyable('crowdvm snapshot save <sandbox-id> my-template')) })
      : table({
        rows, rowLabel: (s) => `${s.name}, ${s.status}`,
        emptyEl: empty({ title: 'No matches', text: 'No snapshot matches this filter.' }),
        cols: [
          { label: h('label.row', h('input', { type: 'checkbox', 'data-all': '', 'aria-label': 'Select all', onchange: (e) => pick(allNames(), e.target.checked) }), 'Name'), name: 'Name', render: (s) => h('div.row', { style: { alignItems: 'baseline' } },
            h('input', { type: 'checkbox', 'data-snap': s.name, 'aria-label': `Select ${s.name}`, onchange: (e) => pick([s.name], e.target.checked) }),
            h('div.grow', s.status === 'ready' ? h('button.link.primary-cell', { type: 'button', title: 'New sandbox from this snapshot', style: { textAlign: 'left' }, onclick: () => deploy(s) }, s.name) : h('span.primary-cell', s.name),
              s.error ? h('span.sub.err', s.error) : null)) },
          { label: 'State', name: '', render: (s) => (s.status === 'ready' ? null : stateChip(s.status)) },
          { label: 'Saved from', render: (s) => (s.sourceSandboxId ? h('a', { href: `/sandboxes/${s.sourceSandboxId}` }, h('code', s.sourceSandboxId)) : null) },
          { label: 'Size', render: (s) => s.type || null },
          { label: 'Disk', cls: 'num', render: (s) => (s.sizeBytes ? bytes(s.sizeBytes) : null) },
          { label: 'Saved', cls: 'nowrap', render: (s) => time(s.createdAt) },
          { label: h('span.sr-only', 'Actions'), cls: 'act', render: (s) => menuButton([
            { label: 'New sandbox…', disabled: s.status !== 'ready', onClick: () => deploy(s) },
            { label: 'Share codes…', onClick: () => shares(s) },
            s.snapshotId ? { label: 'Browse files', onClick: () => browse({ id: s.snapshotId }) } : null,
            '-',
            { label: 'Delete…', danger: true, onClick: () => remove([s.name]) },
          ], { title: `Actions for ${s.name}` }) },
        ],
      })));
    sync();
  }

  async function load() {
    try {
      const r = await api.get('/saved-snapshots', undefined, { signal: ctx.signal });
      data = r.snapshots || []; allowance = r.allowance;
      for (const n of [...sel]) if (!data.some((s) => s.name === n)) sel.delete(n);
      draw();
    } catch (e) { if (e.name !== 'AbortError' && !data) body.replaceChildren(errorBox(e, load)); }
  }

  const removeSelected = () => remove([...sel]);
  async function remove(list) {
    const one = list.length === 1;
    if (!(await confirmDialog({ title: one ? `Delete ${list[0]}?` : `Delete ${list.length} saved snapshots?`, danger: true, confirm: 'Delete',
      desc: `Sandboxes made from ${one ? 'it' : 'them'} keep working. ${one ? 'Its' : 'Their'} share codes stop working.`,
      body: one ? null : h('p', { style: { overflowWrap: 'anywhere' } }, list.map((n, i) => [i ? ', ' : '', h('code', n)])) }))) return;
    const res = await Promise.allSettled(list.map((n) => api.del(`/saved-snapshots/${encodeURIComponent(n)}`)));
    const failed = res.filter((x) => x.status === 'rejected');
    list.forEach((n, i) => res[i].status === 'fulfilled' && sel.delete(n));
    failed.length ? toastErr(failed[0].reason) : toast(one ? `Deleted ${list[0]}` : `Deleted ${list.length} saved snapshots`);
    load();
  }

  function shares(s) {
    const list = h('div', loading());
    const path = `/saved-snapshots/${encodeURIComponent(s.name)}/shares`;
    const drawShares = async () => {
      try {
        const r = await api.get(path);
        list.replaceChildren(table({
          rows: r.shares || [],
          emptyEl: h('p.faint', 'No share codes yet.'),
          cols: [
            { label: 'Code', render: (x) => [h('code', `${x.codePrefix}…`), x.status === 'active' ? null : [' ', stateChip(x.status)]] },
            { label: 'Used', cls: 'num', render: (x) => `${x.useCount}×` },
            { label: 'Last used', render: (x) => h('span.muted', x.lastUsedAt ? ago(x.lastUsedAt) : 'never') },
            { label: h('span.sr-only', 'Actions'), cls: 'act', render: (x) => x.status === 'active' ? btn('Revoke…', { size: 'sm', kind: 'danger', onClick: async () => {
              if (!(await confirmDialog({ title: 'Revoke this code?', desc: `Nobody can start a new sandbox with ${x.codePrefix}… any more. Sandboxes made with it keep working.`, confirm: 'Revoke', danger: true }))) return;
              try { await api.del(`${path}/${x.id}`); toast('Code revoked'); drawShares(); } catch (e) { toastErr(e); }
            } }) : null },
          ],
        }));
      } catch (e) { list.replaceChildren(errorBox(e, drawShares)); }
    };
    modal({
      title: `Share ${s.name}`, wide: true,
      desc: 'With a code, anyone on this server can start a sandbox from this snapshot. It runs on their account. Environment variables you gave a single sandbox are not passed on.',
      body: list,
      actions: [{ label: 'Close', onClick: () => true }, { label: 'New share code', kind: 'primary', onClick: async () => {
        const r = await api.post(path, {});
        secretDialog({ title: 'Share code created', desc: `It starts a sandbox from ${s.name}.`, secret: r.shareCode, extra: h('div.field', h('span.label', 'How to use it'), copyable(`crowdvm create --from ${r.shareCode}`)) });
        drawShares(); return false;
      } }],
    });
    drawShares();
  }

  draw();
  toolbar.hidden = true;
  await load();
  every(5000, load, ctx.signal);
}
