// Integrated agent: one conversation (live event feed, prompt / steer / interrupt) and the list of all of them.
import { h, icon, btn, ago, time, every, patch, plural } from '../dom.js';
import { api, errText } from '../api.js';
import { section, toast, toastErr, stateChip, status, empty, errorBox } from '../ui.js';
import { fill, sideStyle, blocked, whenUsable } from './tool.js';

const HARNESSES = [['claude', 'Claude Code'], ['codex', 'Codex'], ['opencode', 'OpenCode']];
const harnessName = (v) => HARNESSES.find(([k]) => k === v)?.[1] || v || 'Agent';

export default async function (ctx, root) {
  const id = ctx.id;
  let convId = ctx.query.get('c') || null, convs = [], fresh = false, toEnd = true, sending = false;

  const feed = h('div.feed.grow', { role: 'log', 'aria-live': 'polite', 'aria-label': 'Agent activity', tabindex: '0', style: { minHeight: 0, maxHeight: 'none' } });
  const convList = h('div');
  const ta = h('textarea.textarea', { rows: 2, 'aria-label': 'Prompt' });
  let harness = 'claude';
  try { harness = localStorage.getItem('crowdvm.harness') || harness; } catch { /* storage blocked */ }
  const harnessSel = h('select.select.sm', { 'aria-label': 'Agent' }, HARNESSES.map(([v, l]) => h('option', { value: v, selected: v === harness }, l)));
  harnessSel.addEventListener('change', () => { harness = harnessSel.value; try { localStorage.setItem('crowdvm.harness', harness); } catch { /* */ } });
  const send = btn('Send', { kind: 'primary', onClick: () => submit() });
  const title = h('h2.truncate'), busy = h('span', { role: 'status' });
  const interrupt = btn('Interrupt', { kind: 'danger', size: 'sm', onClick: async () => {
    try { await api.post(`/sandboxes/${id}/interrupt${convId ? `?conversation=${encodeURIComponent(convId)}` : ''}`, {}); toast('Interrupted'); await loadConvs(); loadFeed(); } catch (e) { toastErr(e); }
  } });

  const conv = () => (fresh ? null : convs.find((c) => c.id === convId));

  async function submit() {
    const text = ta.value.trim(); if (!text || sending || blocked(ctx.sb, '')) return;
    sending = send.disabled = true;
    try {
      if (conv()?.running) {
        await api.post(`/sandboxes/${id}/steer`, { message: text, conversation: convId });
        toast('Sent to the running agent');
      } else {
        const b = { prompt: text, provider: harness };
        if (fresh || !convId) b.new = true; else b.conversationId = convId;
        const r = await api.post(`/sandboxes/${id}/prompt`, b);
        if (r.conversationId) convId = r.conversationId;
        fresh = false;
        setUrl();
      }
      ta.value = ''; toEnd = true;
      await Promise.all([loadConvs(), loadFeed()]);
    } catch (e) { toastErr(e); } finally { sending = send.disabled = false; ta.focus(); }
  }
  ta.addEventListener('keydown', (e) => { if (e.key === 'Enter' && (e.ctrlKey || e.metaKey || !e.shiftKey) && !e.isComposing) { e.preventDefault(); submit(); } });

  const setUrl = () => ctx.signal.aborted || history.replaceState(null, '', `/sandboxes/${id}/agent${convId ? `?c=${encodeURIComponent(convId)}` : ''}`);
  function show(cid) { fresh = !cid; convId = cid; toEnd = true; setUrl(); draw(); loadFeed(); }

  const tool = h('div.card', { style: { display: 'flex', flexDirection: 'column', overflow: 'hidden' } },
    h('div.card-head', { style: { flexWrap: 'nowrap' } }, h('div.row.grow', title, busy),
      h('div.row', interrupt, btn('New', { size: 'sm', title: 'New conversation', onClick: () => { show(null); ta.focus(); } }))),
    feed,
    h('div.composer', { style: { flexDirection: 'column', alignItems: 'stretch' } }, ta,
      h('div.row', harnessSel, h('span.small.faint.hide-xs', 'Enter sends, Shift+Enter starts a new line'), h('span.grow'), send)));
  const side = h('div', { style: sideStyle }, section({ title: 'Conversations', body: convList }));
  root.append(h('div.grid.side', { style: { rowGap: '16px', columnGap: '32px' } }, tool, side));
  fill(tool, ctx, { side, min: 380 });

  function draw() {
    const c = conv(), why = blocked(ctx.sb, 'talk to its agent');
    title.textContent = title.title = c ? c.lastPromptPreview || 'Untitled' : 'New conversation';
    patch(busy, !!c?.running, (r) => r && status('busy', 'working'));
    interrupt.hidden = !c?.running;
    harnessSel.hidden = !!c?.running; // a running turn keeps its agent
    send.textContent = c?.running ? 'Steer' : 'Send';
    ta.disabled = !!why; send.disabled = !!why || sending; harnessSel.disabled = !!why;
    ta.placeholder = why || (c?.running ? 'Tell the running agent something…' : 'What should the agent do in this sandbox?');
    patch(convList, { convs, convId, fresh }, () => (!convs.length ? h('p.faint', 'No conversations yet.')
      : h('div', { style: { margin: '0 -8px' } }, convs.map((x) => h('button.fitem', { type: 'button', 'aria-current': x === c ? 'true' : null, style: { borderRadius: '6px', padding: '8px', background: x === c ? 'var(--surface-3)' : null }, onclick: () => show(x.id) },
        h('span.grow',
          h('span.truncate', { style: { display: 'block', font: '14px/20px var(--font)' } }, x.lastPromptPreview || 'Untitled'),
          h('span.small', { style: { color: 'var(--text-2)' } }, `${harnessName(x.lastHarness)} · ${plural(x.prompts, 'prompt')} · ${ago(x.lastPromptAt)}`)),
        x.running ? status('busy', 'working') : null)))));
  }

  async function loadConvs() {
    try {
      const r = await api.get(`/sandboxes/${id}/conversations`, undefined, { signal: ctx.signal });
      convs = r.conversations || [];
      if (!convId && !fresh) convId = (convs.find((c) => c.current) || convs[0])?.id || null;
      draw();
    } catch (e) { if (e.name !== 'AbortError') { draw(); convList._key = null; convList.replaceChildren(h('p.faint', errText(e))); } }
  }

  async function loadFeed() {
    const cid = convId;
    if (fresh || !cid) {
      patch(feed, 'new', () => h('div', { style: { margin: 'auto' } }, empty({ title: 'Start a conversation',
        text: ['Describe a task. The agent works in this sandbox with its files, tools and desktop, on your ', h('a', { href: '/ai' }, 'AI credentials'), '. While it works you can steer it.'] })));
      return;
    }
    try {
      const r = await api.get(`/sandboxes/${id}/events`, { conversation: cid, limit: 200 }, { signal: ctx.signal });
      if (fresh || cid !== convId) return; // another one was opened meanwhile
      const atBottom = toEnd || feed.scrollHeight - feed.scrollTop - feed.clientHeight < 40;
      patch(feed, [r.events || [], !!conv()?.running], ([evs, on]) => renderEvents(evs, on));
      if (atBottom) feed.scrollTop = feed.scrollHeight;
      toEnd = false;
    } catch (e) { if (e.name !== 'AbortError') { feed._key = null; feed.replaceChildren(errorBox(e, loadFeed)); } }
  }

  await loadConvs();
  await loadFeed();
  every(2000, async () => { await loadConvs(); await loadFeed(); }, ctx.signal);
  if (blocked(ctx.sb, '')) whenUsable(ctx, draw); else ta.focus({ preventScroll: true });
}

function renderEvents(events, running) {
  // keep only the latest streaming partial per task; drop it once its final arrives
  const out = [], partial = new Map();
  for (const ev of events) {
    const d = ev.data || {};
    if (ev.type === 'response' && d.is_streaming) { partial.set(ev.taskId || 'x', ev); continue; }
    if (ev.type === 'response') partial.delete(ev.taskId || 'x');
    out.push(ev);
  }
  out.push(...partial.values());
  if (!out.length) return h('p.faint', { style: { margin: 'auto' } }, 'Nothing here yet.');
  return out.map((ev) => {
    const d = ev.data || {}, when = ev.timestamp ? time(ev.timestamp) : null;
    // What you wrote is a bubble at the right, what the agent did is plain text at the left.
    if (ev.type === 'prompt') {
      return h('div.msg.user', h('div', h('div.bubble', d.prompt), h('div.meta',
        d.status && !['finished', 'completed', 'done'].includes(d.status) ? stateChip(d.status) : null, d.error ? h('span', { style: { color: 'var(--err-text)' } }, d.error) : null, when)));
    }
    if (ev.type === 'steer') return h('div.msg.user', h('div', h('div.bubble', d.message), h('div.meta', h('span', d.mode ? `steer (${d.mode})` : 'steer'), when)));
    if (ev.type === 'response') {
      const tools = (d.tools || []).map((t) => h('div.tool', { style: { overflowWrap: 'anywhere' } }, h('b', t.name || t.tool || 'tool'), ' ', String(t.input?.command || t.input?.path || t.summary || (t.input ? JSON.stringify(t.input) : '')).slice(0, 240)));
      return h('div.msg', h('div.stack.tight', tools, d.content ? h('div', { style: { whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' } }, d.content) : null,
        h('div.meta', d.model ? h('span', d.model) : null, d.is_streaming && running ? status('busy', 'typing') : when)));
    }
    if (ev.type === 'usage_limit') return h('div.notice.warn', icon('alert'), h('div', d.message || 'The provider usage limit was reached.'));
    return h('div.sysline', ev.type.replace(/_/g, ' '), when);
  });
}
