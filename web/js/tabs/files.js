// File browser + editor over the guest files API. On a phone it shows the list or the open file, not both.
import { h, btn, bytes, ago, icon, plural } from '../dom.js';
import { api } from '../api.js';
import { modal, toast, toastErr, confirmDialog, field, empty, loading, menuButton, errorBox } from '../ui.js';
import { sbAccess } from '../sbx.js';
import { snapshotBrowser, pathNav } from './snapshots.js';
import { fill, blocked, whenUsable } from './tool.js';

const HOME = '/home/user';
const MAX_EDIT = 2 * 1024 * 1024;

export default async function open(ctx, root) {
  const id = ctx.id;
  const why = blocked(ctx.sb, 'browse and edit its files');
  if (why) {
    // Stopped: browse the latest snapshot read-only (no need to resume).
    const snap = await api.get(`/sandboxes/${id}/snapshots/latest`).then((r) => r.snapshot, () => null);
    if (snap) {
      const el = snapshotBrowser(snap.id);
      root.replaceChildren(h('div.notice', { style: { marginBottom: '12px' } }, h('div', `Read-only files of the last snapshot, ${ago(snap.createdAt)}. ${sbAccess(ctx.sb) === 'view' ? 'Only its creator can edit them.' : why.replace('browse and edit', 'edit')}`)), el);
      fill(el, ctx);
    } else root.replaceChildren(empty({ title: 'No files to show', text: why }));
    return whenUsable(ctx, () => open(ctx, root));
  }

  let cwd = ctx.query.get('path') || HOME, entries = [], sel = null, dirty = false, hidden = false;
  const pathbar = h('nav.pathbar.grow', { 'aria-label': 'Current folder' });
  const list = h('div.list', { role: 'group', 'aria-label': 'Files', style: { maxHeight: 'none', borderBottom: 0 } });
  const viewer = h('div.viewer');
  const fileInput = h('input', { type: 'file', hidden: true, multiple: true });
  const card = h('div.card', { style: { display: 'flex', flexDirection: 'column', overflow: 'hidden' } },
    h('div.card-head', pathbar, h('div.row',
      btn('New…', { size: 'sm', onClick: newItem }),
      btn('Upload…', { size: 'sm', onClick: () => fileInput.click() }),
      menuButton(() => [
        { label: 'Refresh', onClick: refresh },
        { label: 'Show hidden files', checked: hidden, onClick: () => { hidden = !hidden; drawList(); } },
      ], { title: 'More', size: 'sm' }))),
    h('div.files.grow', { style: { minHeight: 0, gridTemplateRows: 'minmax(0, 1fr)' } }, list, viewer));
  root.replaceChildren(card, fileInput);
  fill(card, ctx, { min: 380 });

  const narrow = matchMedia('(max-width: 860px)');
  const back = btn('', { ico: 'back', size: 'sm', kind: 'ghost', title: 'Back to the list', onClick: async () => { if (await mayLeave()) closeFile(); } });
  const panes = () => { list.hidden = narrow.matches && !!sel; viewer.hidden = narrow.matches && !sel; back.hidden = !narrow.matches; };
  narrow.addEventListener('change', panes, { signal: ctx.signal });

  const join = (dir, name) => (dir.endsWith('/') ? dir : dir + '/') + name;
  const mayLeave = async () => !dirty || confirmDialog({ title: 'Discard changes?', desc: 'The open file has unsaved edits.', confirm: 'Discard', danger: true });

  function drawPath() {
    const parts = cwd.split('/').filter(Boolean);
    pathNav(pathbar, '/', parts, (n) => cd('/' + parts.slice(0, n).join('/')));
  }

  function drawList() {
    const show = entries.filter((e) => hidden || !e.name.startsWith('.'))
      .sort((a, b) => (b.isDir - a.isDir) || a.name.localeCompare(b.name));
    list.replaceChildren(
      cwd === '/' ? '' : h('button.fitem', { type: 'button', title: 'Up one folder', onclick: () => cd(cwd.replace(/\/+[^/]*\/*$/, '') || '/') }, icon('folder', 'sm'), '..'),
      ...show.map((e) => h('button.fitem', { type: 'button', 'aria-current': sel?.path === e.path ? 'true' : null, title: e.path,
        style: { background: sel?.path === e.path ? 'var(--surface-3)' : null }, onclick: () => (e.isDir ? cd(e.path) : openFile(e)) },
      icon(e.isDir ? 'folder' : 'file', 'sm'), h('span.truncate', e.name, e.isSymlink ? h('span.faint', ' →') : null), e.isDir ? null : h('span.sz.nowrap', bytes(e.size, 0)))),
      show.length ? '' : h('p.faint', { style: { padding: '8px 12px' } }, entries.length ? `Only hidden files (${entries.length}).` : 'Empty folder.'));
  }

  function closeFile(note = '') {
    sel = null; dirty = false;
    viewer.replaceChildren(empty({ title: 'No file open', text: `${plural(entries.length, 'item')} in this folder${note}` }));
    panes(); drawList();
  }

  async function cd(path) {
    if (!(await mayLeave())) return;
    list.replaceChildren(loading(''));
    list.hidden = false;
    try {
      const r = await api.get(`/sandboxes/${id}/files/list`, { path }, { signal: ctx.signal });
      cwd = r.path || path; entries = r.files || [];
      history.replaceState(null, '', `/sandboxes/${id}/files?path=${encodeURIComponent(cwd)}`);
      drawPath(); closeFile(r.truncated ? ' (the list is cut)' : '');
    } catch (e) { if (e.name === 'AbortError') return; sel = null; dirty = false; viewer.replaceChildren(); panes(); list.replaceChildren(h('div', { style: { margin: '12px' } }, errorBox(e, () => cd(path)))); }
  }

  // Read the folder again and keep the open file.
  async function refresh() {
    try { entries = (await api.get(`/sandboxes/${id}/files/list`, { path: cwd })).files || []; drawList(); } catch (e) { toastErr(e); }
  }

  async function openFile(e) {
    if (sel?.path === e.path || !(await mayLeave())) return;
    sel = e; dirty = false; drawList(); panes();
    const save = btn('Save', { kind: 'primary', size: 'sm', disabled: true, title: 'Ctrl+S' });
    save.hidden = true;
    const head = h('div.card-head', { style: { flexWrap: 'nowrap' } },
      back,
      h('div.grow', h('h3.truncate', { title: e.path }, e.name), h('div.sub', [bytes(e.size), e.mode, `changed ${ago(e.modifiedAt)}`].filter(Boolean).join(' · '))),
      h('div.row', save, menuButton([
        { label: 'Download', onClick: () => download(e.path) },
        { label: 'Rename or move…', onClick: () => move(e) },
        '-', { label: 'Delete…', danger: true, onClick: () => remove(e) },
      ], { title: `Actions for ${e.name}`, size: 'sm' })));
    const show = (...kids) => { if (sel === e) viewer.replaceChildren(head, ...kids); };
    const noEdit = (title, size) => show(empty({ title, text: `${bytes(size)}. Download it to open it.`, action: btn('Download', { onClick: () => download(e.path) }) }));
    show(loading(''));
    if (e.size > MAX_EDIT) return noEdit('Too large to edit here', e.size);
    try {
      const r = await api.get(`/sandboxes/${id}/files`, { path: e.path });
      if (sel !== e) return;
      if (r.encoding === 'base64') return noEdit('Binary file', r.size);
      const ta = h('textarea.textarea', { spellcheck: 'false', autocapitalize: 'none', 'aria-label': `Contents of ${e.name}`, value: r.content, style: { minHeight: 0 } });
      const saveFn = async () => {
        const text = ta.value;
        try {
          await api.put(`/sandboxes/${id}/files`, { path: e.path, content: text });
          if (sel === e) { dirty = ta.value !== text; save.disabled = !dirty; }
          toast(`Saved ${e.name}`);
        } catch (err) { toastErr(err); }
      };
      save.hidden = false;
      save.addEventListener('click', saveFn);
      ta.addEventListener('input', () => { dirty = true; save.disabled = false; });
      ta.addEventListener('keydown', (ev) => { if ((ev.ctrlKey || ev.metaKey) && ev.key === 's') { ev.preventDefault(); saveFn(); } });
      show(ta);
    } catch (err) { show(h('div', { style: { margin: '12px' } }, errorBox(err))); }
  }

  async function download(path) {
    try {
      const r = await api.post(`/sandboxes/${id}/files/download-url`, { path, ttlSeconds: 300 });
      const a = h('a', { href: r.url, download: path.split('/').pop(), 'data-native': '' }); document.body.append(a); a.click(); a.remove();
    } catch (e) { toastErr(e); }
  }

  async function remove(e) {
    if (!(await confirmDialog({ title: `Delete ${e.name}?`, desc: e.path, confirm: 'Delete', danger: true }))) return;
    try { await api.del(`/sandboxes/${id}/files`, { path: e.path }); dirty = false; toast(`Deleted ${e.name}`); cd(cwd); } catch (err) { toastErr(err); }
  }

  function move(e) {
    const dest = h('input.input.mono', { value: e.path, spellcheck: 'false', autocapitalize: 'none' });
    modal({ title: 'Rename or move', submit: true, body: field('New path', dest, dirty ? 'Unsaved edits are not moved. Save them first.' : null),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Move', kind: 'primary', submit: true, onClick: async () => {
        await api.post(`/sandboxes/${id}/files/move`, { source: e.path, destination: dest.value.trim() }); dirty = false; cd(cwd);
      } }] });
  }

  function newItem() {
    const name = h('input.input.mono', { placeholder: 'notes.md or src/', spellcheck: 'false', autocapitalize: 'none' });
    modal({ title: 'New file or folder', desc: h('code', cwd), submit: true, body: field('Name', name, 'End with / to make a folder.'),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Create', kind: 'primary', submit: true, onClick: async () => {
        const n = name.value.trim(); if (!n) throw new Error('Enter a name.');
        const path = n.startsWith('/') ? n : join(cwd, n);
        if (n.endsWith('/')) await api.post(`/sandboxes/${id}/files/folder`, { path: path.replace(/\/+$/, '') });
        else {
          if (entries.some((x) => x.path === path)) throw new Error(`${n} exists already.`);
          await api.put(`/sandboxes/${id}/files`, { path, content: '' });
        }
        await refresh();
        const e = entries.find((x) => x.path === path);
        if (e && !e.isDir) openFile(e);
      } }] });
  }

  fileInput.addEventListener('change', async () => {
    for (const f of fileInput.files) {
      try {
        const r = await api.post(`/sandboxes/${id}/files/upload-url`, { path: join(cwd, f.name), ttlSeconds: 600 });
        const res = await fetch(r.url, { method: r.method || 'PUT', body: f });
        if (!res.ok) throw new Error(`Upload of ${f.name} failed (HTTP ${res.status}).`);
        toast(`Uploaded ${f.name}`);
      } catch (e) { toastErr(e); }
    }
    fileInput.value = '';
    refresh();
  });

  addEventListener('beforeunload', (e) => { if (dirty) { e.preventDefault(); e.returnValue = ''; } }, { signal: ctx.signal });

  drawPath();
  await cd(cwd);
}
