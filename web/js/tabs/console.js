// Command console: followed commands (NDJSON), and next to it the sandbox's command history.
// Not a PTY: each line runs as its own `bash -lc` command in the guest.
import { h, btn, ago, every, patch, duration, bytes, copy } from '../dom.js';
import { api, stream, errText } from '../api.js';
import { section, table, stateChip, status, modal, toast, toastErr, menuButton } from '../ui.js';
import { fill, sideStyle, blocked, whenUsable } from './tool.js';

const took = (c) => (c.finishedAt ? duration((new Date(c.finishedAt) - new Date(c.startedAt)) / 1000) : null);
const size = (c) => bytes((c.stdoutBytes || 0) + (c.stderrBytes || 0));

export default async function (ctx, root) {
  const id = ctx.id;
  const out = h('div.console', { role: 'log', 'aria-live': 'polite', 'aria-label': 'Command output', tabindex: '0', style: { minHeight: 0, maxHeight: 'none' } });
  const input = h('input', { 'aria-label': 'Command', autocomplete: 'off', spellcheck: 'false', autocapitalize: 'none', placeholder: 'Type a command' });
  const cwd = h('input.input.sm.mono', { placeholder: '~', 'aria-label': 'Working directory', title: 'The folder commands run in', autocomplete: 'off', spellcheck: 'false', autocapitalize: 'none', style: { flex: '1 1 64px', maxWidth: '200px', width: 0 } });
  const timeout = h('select.select.sm', { 'aria-label': 'Time limit', title: 'A command is stopped after this time' },
    [['30', '30 s'], ['120', '2 min'], ['600', '10 min']].map(([v, l]) => h('option', { value: v }, l)));
  const bg = h('input', { type: 'checkbox' });
  const busy = h('span.row', { role: 'status' });
  const clear = btn('Clear', { size: 'sm', onClick: () => out.replaceChildren() });
  const stop = btn('Stop', { size: 'sm', title: 'Ctrl+C', onClick: () => running?.stop?.() });
  stop.hidden = true;
  const hist = [];
  let hi = 0, running = null;

  const line = (cls, text) => { out.append(h('span', { class: cls }, text)); out.scrollTop = out.scrollHeight; };
  const prompt = h('span.truncate', { style: { maxWidth: '40%' } }, '~ $');
  cwd.addEventListener('input', () => { prompt.textContent = `${cwd.value || '~'} $`; });

  line('dim', 'Each line runs as its own command, without a TTY. Ctrl+C stops it.\n');

  async function run(cmd) {
    line('cmd', cmd + '\n');
    hist.push(cmd); hi = hist.length;
    const body = { command: cmd, timeoutSeconds: Number(timeout.value) };
    if (cwd.value.trim()) body.cwd = cwd.value.trim();
    if (bg.checked) {
      try {
        const r = await api.post(`/sandboxes/${id}/commands`, { ...body, detached: true });
        line('dim', `started in background: pid ${r.pid ?? r.processId}${r.commandId ? `, ${r.commandId}` : ''}\n`);
      } catch (e) { line('err', errText(e) + '\n'); }
      loadHistory();
      return;
    }
    // Started detached and followed, so that Stop can end it. Leaving the page ends only the following.
    const off = { stdout: 0, stderr: 0 }, t0 = performance.now();
    running = {};
    busy.replaceChildren(h('span.spinner'), 'running'); clear.hidden = true;
    try {
      const { timeoutSeconds: killAfterSeconds, ...rest } = body;
      const r = await api.post(`/sandboxes/${id}/commands`, { ...rest, detached: true, killAfterSeconds });
      const pid = r.processId ?? r.pid;
      running.stop = () => { running.stop = null; stop.disabled = true; line('dim', '^C\n'); api.del(`/sandboxes/${id}/commands/${pid}`).catch((e) => line('err', `${errText(e)}\n`)); };
      stop.hidden = stop.disabled = false;
      for (let more = true; more;) {
        more = false;
        await stream(`/sandboxes/${id}/commands/${pid}/stream?stdoutOffset=${off.stdout}&stderrOffset=${off.stderr}`, null, (f) => {
          if (f.type === 'stdout' || f.type === 'stderr') { line(f.type === 'stderr' ? 'err' : '', f.data); off[f.type] = f.nextOffset ?? off[f.type]; }
          else if (f.type === 'exit') line(f.exitCode === 0 ? 'exit-ok' : 'exit-bad', `${out.lastChild?.textContent?.endsWith('\n') ? '' : '\n'}[${f.exitCode != null ? `exit ${f.exitCode}` : f.signal || 'ended'}${f.timedOut ? ', time limit' : ''} · ${duration((performance.now() - t0) / 1000)}]\n`);
          else if (f.type === 'reconnect') more = true;
          else if (f.type === 'error') line('err', `${f.message || f.error}\n`);
        }, ctx.signal);
      }
    } catch (e) {
      if (e.name !== 'AbortError') line('err', `${errText(e)}\n`);
    } finally {
      running = null; busy.replaceChildren(); stop.hidden = true; clear.hidden = false; loadHistory();
    }
  }

  input.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !running) {
      const cmd = input.value.trim(); if (!cmd) return;
      input.value = '';
      if (cmd === 'clear') { out.replaceChildren(); return; }
      run(cmd);
    } else if (e.key === 'c' && e.ctrlKey && running) { e.preventDefault(); running.stop?.(); }
    else if (e.key === 'l' && e.ctrlKey) { e.preventDefault(); out.replaceChildren(); }
    else if (e.key === 'ArrowUp' && hist.length) { e.preventDefault(); hi = Math.max(0, hi - 1); input.value = hist[hi]; }
    else if (e.key === 'ArrowDown' && hist.length) { e.preventDefault(); hi = Math.min(hist.length, hi + 1); input.value = hist[hi] || ''; }
  });

  // The terminal is dark in both themes, and so are the controls in it.
  const term = h('div.term', { style: { colorScheme: 'dark' } },
    h('div.term-bar', { style: { flexWrap: 'wrap' } }, h('span.hide-xs', 'Folder'), cwd, h('span.hide-xs', 'Time limit'), timeout,
      h('label.check', { title: 'Start the command and do not wait for it', style: { gap: '6px' } }, bg, 'Background'), h('div.row', { style: { marginLeft: 'auto' } }, busy, stop, clear)),
    out,
    h('div.console-input', prompt, input));

  const histEl = h('div');
  const side = h('div', { style: sideStyle }, section({ title: 'History', count: 'kept 90 days', body: histEl }));
  root.append(h('div.grid.side', { style: { rowGap: '16px', columnGap: '32px' } }, term, side));
  fill(term, ctx, { side });

  const why = blocked(ctx.sb, 'run commands');
  if (why) {
    input.disabled = true; input.placeholder = why;
    whenUsable(ctx, () => { input.disabled = false; input.placeholder = 'Type a command'; loadHistory(); });
  } else input.focus({ preventScroll: true });

  async function loadHistory() {
    try {
      const r = await api.get(`/sandboxes/${id}/command-history`, { limit: 25 });
      patch(histEl, r.commands || [], (rows) => table({
        rows,
        onRow: (c) => showLogs(id, c),
        emptyEl: h('p.faint', 'No commands yet. The ones from the CLI and the API show up here too.'),
        cols: [
          { label: 'Command', render: (c) => h('div', { style: { contain: 'inline-size' } },
            h('button.link.primary-cell.truncate', { type: 'button', title: c.command, style: { display: 'block', maxWidth: '100%' }, onclick: () => showLogs(id, c) }, h('code', c.command)),
            h('span.sub', c.status === 'running' ? [stateChip('running', 'running'), ' · ']
              : c.status !== 'exited' ? `${c.status.replace('_', ' ')} · ` : c.exitCode ? [h('span', { style: { color: 'var(--err-text)' } }, `exit ${c.exitCode}`), ' · '] : null,
            [ago(c.startedAt), took(c), c.mode === 'process' && 'process'].filter(Boolean).join(' · '))) },
          { label: h('span.sr-only', 'Actions'), cls: 'act', render: (c) => menuButton(() => [
            { label: c.status === 'running' ? 'Follow output' : 'Show output', onClick: () => showLogs(id, c) },
            { label: 'Copy command', onClick: () => copy(c.command).then(() => toast('Copied')) },
            { label: 'Run again', disabled: input.disabled, title: 'Puts it in the prompt', onClick: () => { input.value = c.command; input.focus(); } },
            c.status === 'running' && c.processId ? '-' : null,
            c.status === 'running' && c.processId ? { label: 'Stop', danger: true, onClick: async () => {
              try { await api.del(`/sandboxes/${id}/commands/${c.processId}`); toast('Stopped'); loadHistory(); } catch (e) { toastErr(e); }
            } } : null,
          ], { title: `Actions for ${c.command.slice(0, 40)}`, size: 'sm' }) },
        ],
      }));
    } catch (e) { histEl._key = null; histEl.replaceChildren(h('p.faint', errText(e))); }
  }
  await loadHistory();
  every(8000, loadHistory, ctx.signal);
}

// Output of one command. While it runs, polls the logs from the last offset (live follow).
async function showLogs(id, c) {
  const pre = h('div.console', { tabindex: '0', style: { maxHeight: '55vh' }, 'aria-live': 'off' }, h('span.dim', 'Loading…'));
  const info = h('div.row.wrap.muted', { role: 'status', style: { columnGap: '16px' } });
  const ctl = new AbortController();
  const about = (x, st) => info.replaceChildren(st, h('span', ago(x.startedAt)), ...[took(x) && `took ${took(x)}`, `${size(x)} of output`, x.mode, x.cwd && `in ${x.cwd}`].filter(Boolean).map((t) => h('span', t)));
  modal({ title: 'Command output', desc: h('code', { style: { overflowWrap: 'anywhere' } }, c.command), wide: true, body: [info, pre], actions: [{ label: 'Close', onClick: () => true }], onClose: () => ctl.abort() });
  const off = { stdout: 0, stderr: 0 }, dec = (r) => (!r ? '' : r.encoding === 'base64' ? atob(r.data) : r.data || '');
  let first = true, any = false;
  try {
    for (;;) {
      const rs = await Promise.all(['stdout', 'stderr'].map((st) => api.get(`/sandboxes/${id}/command-history/${c.commandId}/logs`, { stream: st, offset: off[st], limit: 1048576 }, { signal: ctl.signal }).catch((e) => { if (e.name === 'AbortError') throw e; return null; })));
      if (first) { pre.replaceChildren(); first = false; }
      const stick = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 8;
      rs.forEach((r, i) => {
        const t = dec(r);
        if (t) { pre.append(h('span', { class: i ? 'err' : '' }, t)); any = true; }
        if (r?.nextOffset != null) off[i ? 'stderr' : 'stdout'] = r.nextOffset;
      });
      if (stick) pre.scrollTop = pre.scrollHeight;
      const done = rs.every((r) => !r || r.done !== false);
      if (done) break;
      about(c, status('busy', 'running'));
      await new Promise((res) => setTimeout(res, 1000));
      if (ctl.signal.aborted) return;
    }
    const fin = c.status === 'running' ? (await api.get(`/sandboxes/${id}/command-history`, { limit: 50 }).catch(() => null))?.commands?.find((x) => x.commandId === c.commandId) || c : c;
    if (!any) pre.append(h('span.dim', '(no output)'));
    about(fin, fin.status === 'running' ? status('busy', 'running') : status(fin.status === 'exited' && fin.exitCode ? 'err' : '', fin.exitCode != null ? `exit ${fin.exitCode}` : fin.status.replace('_', ' ')));
  } catch (err) { if (err.name !== 'AbortError') pre.replaceChildren(h('span.err', errText(err))); }
}
