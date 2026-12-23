// Snapshots of one sandbox, and a read-only file browser for any snapshot
// (also used by the Files tab while the sandbox is stopped and by the Snapshots page).
import { h, icon, btn, bytes, time, num, every, patch } from '../dom.js';
import { api } from '../api.js';
import { section, table, modal, empty, loading, idText, menuButton, confirmDialog, stateChip, toast, toastErr, errorBox } from '../ui.js';
import { saveSnapshotDialog, sbAccess } from '../sbx.js';

export default async function (ctx, root) {
  const id = ctx.id;
  const wrap = h('div', loading());
  root.append(wrap);
  let any = false;
  async function load() {
    try {
      const r = await api.get(`/sandboxes/${id}/snapshots`, { limit: 100 }, { signal: ctx.signal });
      const rows = (r.snapshots || []).sort((a, b) => String(b.createdAt).localeCompare(String(a.createdAt)));
      const counted = rows.some((s) => (s.contentFileCount ?? s.fileCount) != null);
      any = true;
      const view = sbAccess(ctx.sb) === 'view';
      patch(wrap, rows, () => section({
        title: 'Snapshots', count: rows.length || null,
        actions: view ? null : h('div.row', btn('Save as snapshot…', { onClick: () => saveSnapshotDialog(ctx.sb) }),
          rows.length ? menuButton([{ label: 'Delete all…', danger: true, onClick: removeAll }]) : null),
        hint: ['The disk is saved at each stop, and from time to time while the sandbox runs. A snapshot saved under a name goes to ', h('a', { href: '/snapshots' }, 'Snapshots'), '.'],
        body: table({
          rows, onRow: browse,
          emptyEl: empty({ title: 'No snapshots yet', text: 'The first one is taken when the sandbox stops, or at the next save while it runs.' }),
          cols: [
            { label: 'Taken', render: (s) => [h('button.link.primary-cell', { type: 'button', title: 'Browse files', onclick: () => browse(s) }, time(s.createdAt)),
              s.status && s.status !== 'completed' ? [' ', stateChip(s.status)] : null, h('div.sub', idText(s.id))] },
            { label: 'Kind', render: (s) => [s.kind || 'snapshot', h('span.faint', [s.generation != null ? ` #${s.generation}` : '', s.trigger && s.trigger !== s.kind ? ` · ${s.trigger}` : ''].join(''))] },
            { label: 'Added', cls: 'num', render: (s) => bytes(s.sizeBytes) },
            counted ? { label: 'Files', cls: 'num', render: (s) => num(s.contentFileCount ?? s.fileCount) } : null,
            { label: h('span.sr-only', 'Actions'), cls: 'act', render: (s) => menuButton([
              { label: 'Browse files', onClick: () => browse(s) },
              { label: 'Download files (.tar)', href: filesUrl(s.id, '') },
              { label: 'Disk image layers…', onClick: () => layers(s) },
              '-',
              view ? null : { label: 'Delete…', danger: true, onClick: () => remove(s) },
            ], { title: `Actions for ${s.id}` }) },
          ].filter(Boolean),
        }),
      }));
    } catch (e) { if (e.name !== 'AbortError' && !any) wrap.replaceChildren(errorBox(e, load)); }
  }
  async function remove(s) {
    if (!(await confirmDialog({ title: 'Delete this snapshot?', desc: 'You cannot go back to this state any more. Later snapshots keep working.', confirm: 'Delete', danger: true, typeToConfirm: s.id }))) return;
    try { await api.del(`/snapshots/${s.id}`, undefined, { headers: { 'X-CrowdVM-Confirm-Delete': s.id } }); toast('Snapshot deleted'); load(); } catch (e) { toastErr(e); }
  }
  async function removeAll() {
    if (!(await confirmDialog({ title: 'Delete all snapshots of this sandbox?', desc: 'Every automatic snapshot is deleted. Snapshots saved under a name, and shares, keep the state they need.', confirm: 'Delete all', danger: true, typeToConfirm: id }))) return;
    try {
      const r = await api.del(`/sandboxes/${id}/snapshots`, undefined, { headers: { 'X-CrowdVM-Confirm-Delete': id } });
      toast(`Deleting ${(r.operations || []).length} snapshot(s)`); load();
    } catch (e) { toastErr(e); }
  }
  await load();
  every(10000, load, ctx.signal);
}

const filesUrl = (sid, path) => `/api/v1/snapshots/${encodeURIComponent(sid)}/files?path=${encodeURIComponent(path)}`;

async function layers(s) {
  const box = h('div', loading());
  modal({ title: 'Disk image layers', desc: 'The qcow2 files this snapshot is made of, newest last. A link works for one hour without signing in.', wide: true, body: box, actions: [{ label: 'Close', onClick: () => true }] });
  try {
    const r = await api.get(`/snapshots/${s.id}/download`);
    const rows = [...(r.baseImage ? [{ ...r.baseImage, label: 'base image' }] : []), ...(r.chunks || [])];
    box.replaceChildren(table({ rows, emptyEl: h('p.faint', 'No layers.'), cols: [
      { label: 'Layer', render: (c) => h('code', { style: { overflowWrap: 'anywhere' } }, c.label || c.snapshotId || c.id) },
      { label: 'Size', cls: 'num', render: (c) => bytes(c.sizeBytes) },
      { label: h('span.sr-only', 'Download'), cls: 'act', render: (c) => c.signedUrl ? h('a.btn.ghost.icon', { href: c.signedUrl, download: '', title: 'Download', 'aria-label': 'Download this layer' }, icon('download')) : null },
    ] }));
  } catch (e) { box.replaceChildren(errorBox(e)); }
}

export function browse(s) {
  const el = snapshotBrowser(s.id);
  el.style.height = '60vh';
  modal({ title: 'Snapshot files', desc: h('code', s.id), wide: true, body: el, actions: [{ label: 'Close', onClick: () => true }] });
}

// A path as buttons: the first part, then the folders. go(n) opens the first n of them.
export function pathNav(el, first, parts, go) {
  const step = (n, text) => h('button.truncate', { type: 'button', title: text, 'aria-current': n === parts.length ? 'true' : null, style: { maxWidth: 'min(100%, 24ch)' }, onclick: () => go(n) }, text);
  el.replaceChildren(step(0, first), ...parts.flatMap((p, i) => [i || first !== '/' ? h('span.faint', '/') : '', step(i + 1, p)]));
}

// Read-only browser over GET /snapshots/{id}/tree (paths relative to /home/user).
// Files and folders download through /snapshots/{id}/files (folders as .tar). The caller sets its height.
export function snapshotBrowser(sid) {
  let entries = [];
  const pathbar = h('nav.pathbar.grow', { 'aria-label': 'Current folder' });
  const meta = h('span.small.faint');
  const list = h('div.grow', { style: { overflow: 'auto' } }, loading('Reading the snapshot. The first time takes a moment.'));
  const el = h('div.card', { style: { display: 'flex', flexDirection: 'column', overflow: 'hidden' } },
    h('div.card-head', pathbar, h('div.row', meta, h('a.btn.sm', { href: filesUrl(sid, ''), download: '', title: 'All files as one .tar' }, 'Download all'))), list);
  const say = (kid) => list.replaceChildren(h('div', { style: { padding: '12px' } }, kid));

  function cd(p) {
    const parts = p ? p.split('/') : [], up = (n) => parts.slice(0, n).join('/');
    pathNav(pathbar, '~', parts, (n) => cd(up(n)));
    const pre = p ? `${p}/` : '';
    const kids = entries.filter((e) => e.path.startsWith(pre) && !e.path.slice(pre.length).includes('/'))
      .sort((a, b) => (a.kind === 'dir' ? 0 : 1) - (b.kind === 'dir' ? 0 : 1) || a.path.localeCompare(b.path));
    list.replaceChildren(
      p ? h('button.fitem', { type: 'button', title: 'Up one folder', onclick: () => cd(up(-1)) }, icon('folder', 'sm'), '..') : '',
      ...kids.map((e) => {
        const name = e.path.slice(pre.length), dir = e.kind === 'dir';
        return h('div.row', { style: { gap: 0, paddingRight: '8px' } },
          h(dir ? 'button.fitem.grow' : 'div.fitem.grow', { type: dir ? 'button' : null, style: { cursor: dir ? null : 'default' }, onclick: dir ? () => cd(e.path) : null },
            icon(dir ? 'folder' : 'file', 'sm'), h('span.truncate', { title: name }, name), !dir && e.size != null ? h('span.sz.nowrap', bytes(e.size, 0)) : null),
          h('a.btn.ghost.sm.icon', { href: filesUrl(sid, e.path), download: '', title: `Download ${name}${dir ? ' (.tar)' : ''}`, 'aria-label': `Download ${name}` }, icon('download')));
      }),
      kids.length ? '' : h('p.faint', { style: { padding: '8px 12px' } }, 'Empty folder.'));
  }
  (async () => {
    try {
      const r = await api.get(`/snapshots/${encodeURIComponent(sid)}/tree`);
      if (r.treeAvailable === false) return say(h('p.muted', `The file list is not available${r.reason ? ` (${r.reason.replace(/_/g, ' ')})` : ''}. You can download all files.`));
      entries = r.entries || [];
      meta.textContent = `${num(r.fileCount)} files · ${bytes(r.totalSizeBytes)}${r.truncated ? ' · the list is cut' : ''}`;
      cd('');
    } catch (e) { say(errorBox(e)); }
  })();
  return el;
}
