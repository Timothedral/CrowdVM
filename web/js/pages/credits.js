// Credits: how much is left, how fast it goes, where it went, and what a sandbox costs.
import { h, icon, btn, num, time, duration } from '../dom.js';
import { api, isMissing } from '../api.js';
import { pageHead, section, stats, table, loading, errorBox, empty } from '../ui.js';
import { SIZES, sizeText } from '../sbx.js';

const LIVE = ['ready', 'idle', 'running', 'provisioning', 'provisioned', 'cloning'];
const signed = (n, dp) => `${n >= 0 ? '+' : '−'}${num(Math.abs(n), dp)}`;

export default async function (ctx) {
  ctx.title('Credits');
  const head = h('div', pageHead({ title: 'Credits' })), body = h('div', loading());
  ctx.root.append(head, body);

  async function load() {
    try {
      const o = { signal: ctx.signal };
      const [c, lim, sbs] = await Promise.all([api.get('/credits', { days: 30 }, o), api.get('/limits', undefined, o).catch(() => null),
        api.get('/sandboxes', { limit: 200, include: 'cost,deletedCost' }, o).catch(() => null)]);
      draw(normCredits(c), lim, sbs);
    } catch (e) {
      if (e.name === 'AbortError') return;
      body.replaceChildren(isMissing(e) ? empty({ title: 'No credits on this server', text: 'The server admin can turn on credit accounting.' }) : errorBox(e, load));
    }
  }

  function draw(x, lim, sbs) {
    const burn = x.burnPerHour ?? (sbs?.sandboxes || []).filter((s) => LIVE.includes(s.state)).reduce((t, s) => t + (s.billingMultiplier || 0), 0);
    const days = x.daily || [], active = days.some((d) => d.earned || d.spent);
    if (x.enforced === false) head.replaceChildren(pageHead({ title: 'Credits', meta: ['Not enforced on this server: sandboxes start and run even below zero.'] }));
    body.replaceChildren(
      stats([
        { label: 'Balance', value: num(x.balance, 1), hint: x.balance < 0 ? 'below zero' : burn > 0 ? `lasts about ${duration((x.balance / burn) * 3600)} at this rate` : null },
        { label: 'Spending now', value: num(burn, 2), of: 'hour', hint: lim ? `${num(lim.activeSandboxes ?? 0)} of ${lim.maxActiveSandboxes ?? '∞'} sandboxes running` : null },
        { label: x.spent30d != null ? 'Spent in 30 days' : 'Spent', value: num(x.spent30d ?? x.spentAll, 1), hint: 'by your sandboxes' },
        { label: x.earned30d != null ? 'Earned in 30 days' : 'Earned', value: num(x.earned30d ?? x.earnedAll, 1), hint: 'by your nodes' },
      ]),
      ...[
        active ? section({ title: 'Last 30 days', body: chart(days) }) : null,
        sbs ? month(sbs) : null,
        section({ title: 'History', body: short(x.ledger, (rows) => table({ rows, emptyEl: h('p.faint', 'Nothing yet.'), cols: [
          { label: 'What', cls: 'wrap', render: (e) => [h('span.primary-cell', e.description),
            e.sandboxId ? h('span.sub', h('a', { href: `/sandboxes/${e.sandboxId}` }, h('code', e.sandboxId)))
              : e.nodeId ? h('span.sub', h('a', { href: `/nodes/${encodeURIComponent(e.nodeId)}` }, e.nodeName || h('code', e.nodeId))) : e.nodeName ? h('span.sub', e.nodeName) : null] },
          { label: 'When', render: (e) => h('span.muted', time(e.at)) },
          { label: 'Credits', cls: 'num', render: (e) => signed(e.amount, 2) },
        ] })) }),
        section({ title: 'Rates', hint: ['One credit is one hour of a default sandbox. ', x.earnRate == null ? null : x.earnRate === 1 ? 'A node earns what the sandboxes on it spend. ' : `A node earns ${num(x.earnRate, 2)} times what the sandboxes on it spend. `, 'Admins can grant credits.'],
          body: table({ rows: SIZES, cols: [
            { label: 'Size', render: (s) => h('span.primary-cell', s.name) },
            { label: 'Machine', render: (s) => h('span.muted', sizeText({ type: s.name })) },
            { label: 'Credits per hour', cls: 'num', render: (s) => num(x.rates?.multipliers?.[s.name] ?? s.multiplier, 2) },
          ] }) }),
      ].filter(Boolean));
  }
  await load();
}

// A long list starts with 10 rows.
function short(rows, render) {
  if (rows.length <= 12) return render(rows);
  const box = h('div', render(rows.slice(0, 10)), btn(`Show all ${num(rows.length)}`, { size: 'sm', onClick: () => box.replaceChildren(render(rows)), attrs: { style: 'margin-top:8px' } }));
  return box;
}

// Credits spent this calendar month per sandbox, and by the ones deleted since.
function month(r) {
  const rows = (r.sandboxes || []).filter((s) => s.cost?.credits > 0).map((s) => ({ ...s, credits: s.cost.credits }));
  if (r.deletedCost?.seconds > 0) rows.push({ deleted: true, credits: r.deletedCost.seconds / 3600 });
  rows.sort((a, b) => b.credits - a.credits);
  const total = rows.reduce((t, s) => t + s.credits, 0), since = rows.find((s) => s.cost)?.cost.since || r.deletedCost?.since;
  return section({ title: 'This month by sandbox', count: total > 0 ? `${num(total, 2)} credits${since ? ` since ${new Date(since).toLocaleDateString()}` : ''}` : null,
    body: short(rows, (list) => table({ rows: list, emptyEl: h('p.faint', 'No sandbox ran this month.'), cols: [
      { label: 'Name', render: (s) => (s.deleted ? h('span.muted', 'Deleted sandboxes') : h('a.primary-cell', { href: `/sandboxes/${s.id}` }, s.name || s.id)) },
      { label: 'Size', render: (s) => (s.deleted ? null : h('span.muted', s.type || 'default')) },
      { label: 'Credits', cls: 'num', render: (s) => num(s.credits, 2) },
    ] })) });
}

// Accept both the documented shape and the server's {wallet,ledger:[{delta,reason,createdAt}],earnedCredits,…}.
function normCredits(r) {
  const w = r.wallet || {};
  return {
    ...r, balance: r.balance ?? w.balanceCredits ?? 0, enforced: r.enforced ?? w.enforced,
    earnedAll: r.earnedCredits, spentAll: r.spentCredits, earnRate: r.earnRate ?? r.rates?.nodeEarnRate,
    ledger: (r.ledger || []).map((e) => ({ ...e, at: e.at || e.createdAt, amount: e.amount ?? e.delta ?? 0, description: e.description || e.reason || e.kind })),
  };
}

// One bar up (earned) and one down (spent) per day, on one scale. Hover a day, or focus the chart and use the arrow keys.
function chart(days) {
  const tip = h('div.tip', { hidden: true }), wrap = h('div.chart');
  const day = (d) => new Date(`${d.day}T00:00`).toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
  const swatch = (n) => h('span.sw', { style: { background: `var(--series-${n})` } });
  const peak = Math.max(...days.map((d) => Math.max(d.earned || 0, d.spent || 0))), unit = 10 ** Math.floor(Math.log10(peak));
  const max = [1, 2, 5, 10].map((k) => k * unit).find((v) => v >= peak); // a round number for the axis
  const s = (tag, attrs, ...kids) => { const el = document.createElementNS('http://www.w3.org/2000/svg', tag); for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v); el.append(...kids); return el; };
  let width = 0, sel = days.length - 1;

  function draw() {
    const H = 200, top = 8, bottom = 24, left = 40, half = (H - top - bottom) / 2, mid = top + half;
    const step = (width - left) / days.length, w = Math.max(2, Math.min(14, step - 2)), r = Math.min(4, w / 2);
    // dir 1 grows up, -1 down. Only the data end is round.
    const bar = (x, v, dir) => {
      const len = ((v || 0) / max) * half, q = Math.min(r, len);
      return len < 0.5 ? '' : `M${x},${mid - dir} v${-dir * (len - q)} q0,${-dir * q} ${q},${-dir * q} h${w - 2 * q} q${q},0 ${q},${dir * q} v${dir * (len - q)} z`;
    };
    const text = (x, y, anchor, t) => s('text', { class: 'axis-text', x, y, 'text-anchor': anchor }, t);
    const cols = days.map((d, i) => {
      const g = s('g', { class: 'col', role: 'img', tabindex: i === sel ? 0 : -1, 'aria-label': `${day(d)}: earned ${num(d.earned || 0, 1)}, spent ${num(d.spent || 0, 1)}` },
        s('rect', { class: 'hit', x: left + i * step, y: top, width: step, height: 2 * half }),
        s('path', { class: 's1', d: bar(left + i * step + (step - w) / 2, d.earned, 1) }), s('path', { class: 's2', d: bar(left + i * step + (step - w) / 2, d.spent, -1) }));
      const show = () => {
        tip.replaceChildren(h('b', day(d)), h('div', swatch(1), `Earned ${num(d.earned || 0, 1)}`), h('div', swatch(2), `Spent ${num(d.spent || 0, 1)}`));
        tip.hidden = false;
        const edge = tip.offsetWidth / 2;
        Object.assign(tip.style, { left: `${Math.min(width - edge, Math.max(edge, left + (i + 0.5) * step))}px`, top: `${top + 8}px` });
      };
      const hide = () => { tip.hidden = true; };
      g.addEventListener('mouseenter', show); g.addEventListener('focus', show); g.addEventListener('mouseleave', hide); g.addEventListener('blur', hide);
      return g;
    });
    const svg = s('svg', { viewBox: `0 0 ${width} ${H}`, width, height: H, role: 'group', 'aria-label': 'Credits earned and spent per day. Use the arrow keys to move between days.' },
      s('line', { class: 'grid-line', x1: left, x2: width, y1: top, y2: top }), s('line', { class: 'grid-line', x1: left, x2: width, y1: H - bottom, y2: H - bottom }),
      text(left - 8, top + 4, 'end', num(max, 2)), text(left - 8, mid + 4, 'end', '0'), text(left - 8, H - bottom + 4, 'end', num(max, 2)),
      ...cols, s('line', { class: 'axis-line', 'pointer-events': 'none', x1: left, x2: width, y1: mid, y2: mid }),
      text(left, H - 4, 'start', day(days[0])), text(left + (width - left) / 2, H - 4, 'middle', day(days[days.length >> 1])), text(width, H - 4, 'end', day(days.at(-1))));
    svg.addEventListener('keydown', (e) => {
      const to = { ArrowLeft: sel - 1, ArrowRight: sel + 1, Home: 0, End: days.length - 1 }[e.key];
      if (to == null || !cols[to]) return;
      e.preventDefault();
      cols[sel].setAttribute('tabindex', -1); sel = to; cols[sel].setAttribute('tabindex', 0); cols[sel].focus();
    });
    tip.hidden = true;
    wrap.replaceChildren(svg, tip);
  }
  new ResizeObserver(([e]) => { const w = Math.round(e.contentRect.width); if (w && w !== width) { width = w; draw(); } }).observe(wrap);
  return h('div.stack',
    h('div.legend', h('span', swatch(1), 'Earned by your nodes'), h('span', swatch(2), 'Spent by your sandboxes')), wrap,
    h('details.more', h('summary', icon('chevron', 'sm'), 'Show as table'), table({ rows: [...days].reverse(), cols: [
      { label: 'Day', render: (d) => day(d) },
      { label: 'Earned', cls: 'num', render: (d) => num(d.earned || 0, 2) },
      { label: 'Spent', cls: 'num', render: (d) => num(d.spent || 0, 2) },
    ] })));
}
