// Statistics: what the machines do right now, did before, and have booked ahead.
// Data: GET /stats?minutes=&node= (web/README.md). The server samples each online machine once a minute.
import { h, icon, num, plural, every, patch, dateTime } from '../dom.js';
import { api, errText } from '../api.js';
import { pageHead, section, table, usage, segmented, loading, errorBox, empty } from '../ui.js';

const RANGES = [['60', '1 h'], ['360', '6 h'], ['1440', '24 h'], ['10080', '7 days']];
const LAST = { 60: 'last hour', 360: 'last 6 h', 1440: 'last 24 h', 10080: 'last 7 days' };
const gib = (mib) => mib / 1024;
const clock = (t, far) => new Date(t).toLocaleString(undefined, { ...(far ? { weekday: 'short' } : {}), hour: '2-digit', minute: '2-digit' });

let minutes = '360'; // kept while the user looks at other pages

export default async function (ctx) {
  ctx.title('Statistics');
  let node = ctx.query.get('node') || '', data = null, asked = 0;
  const head = h('div'), machines = h('div'), cards = h('div', loading()), below = h('div', { style: { marginTop: '32px' } });
  const stale = h('span.small.faint', { role: 'status' });
  ctx.root.append(head, h('div.toolbar', machines), h('div.toolbar', segmented(RANGES, minutes, (v) => { minutes = v; load(); }, 'Time range'), h('span.grow'), stale), cards, below);

  const cpu = timeline('CPU', '--stat-cpu', { used: 'Threads in use', booked: 'vCPU booked', ahead: 'Booked if nothing new starts', unit: 'threads', bookedUnit: 'vCPU', dp: 1 });
  const mem = timeline('Memory', '--stat-memory', { used: 'Total in use', booked: 'Booked by sandboxes', ahead: 'Booked if nothing new starts', unit: 'GiB', dp: 1 });
  const boxes = timeline('Sandboxes', '--stat-sandboxes', { used: 'Running', ahead: 'Running if nothing new starts', unit: '', dp: 0 });

  async function load() {
    const mine = ++asked; // a later choice makes this answer, or its error, old
    let r;
    try { r = await api.get('/stats', { minutes, node: node || undefined }, { signal: ctx.signal }); } catch (e) {
      if (e.name === 'AbortError' || mine !== asked) return;
      if (e.status === 404 && node) return pick('');
      if (!data) cards.replaceChildren(errorBox(e, load)); else stale.textContent = `Could not refresh: ${errText(e)}`;
      return;
    }
    if (mine !== asked) return;
    const first = !data;
    data = r;
    stale.textContent = '';
    if (first) cards.replaceChildren(cpu.el, mem.el, boxes.el);
    draw();
  }
  function pick(id) {
    node = id;
    history.replaceState(null, '', id ? `/stats?node=${encodeURIComponent(id)}` : '/stats');
    load();
  }

  function draw() {
    const all = data.nodes, on = node ? all.filter((n) => n.id === node) : all, sum = (k, of = on) => of.reduce((s, n) => s + n[k], 0);
    // A machine that does not report its load has bookings, but no known use and no known idle rest.
    const known = on.filter((n) => n.known), silent = on.length - known.length, threads = sum('threads', known), memory = gib(sum('memoryTotalMiB', known));
    patch(head, all.length, () => pageHead({ title: 'Statistics', meta: [`${plural(all.length, 'machine')} online`, 'Updates every 5 seconds'] }));
    patch(machines, [all.map((n) => [n.id, n.name, n.sandboxes]), node], () => segmented(
      [['', 'All', all.reduce((s, n) => s + n.sandboxes, 0)], ...all.map((n) => [n.id, n.name, n.sandboxes]),
        ...(node && !on.length ? [[node, 'Offline machine']] : [])], node, pick, 'Machine'));

    const at = Date.parse(data.at), x = [Date.parse(data.from), at, Date.parse(data.until)], gap = 3 * data.stepSeconds * 1000;
    const pts = [...data.points.map((p) => ({ ...p, t: Date.parse(p.at) })).filter((p) => p.t < at - 1000),
      { t: at, cpu: sum('cpu'), vcpuBooked: sum('vcpuBooked'), memoryMiB: sum('memoryMiB'), memoryBookedMiB: sum('memoryBookedMiB'), sandboxes: sum('sandboxes'), tasks: sum('tasks') }];
    const now = pts.at(-1), ahead = data.ahead.map((p) => ({ ...p, t: Date.parse(p.at) }));
    const next = ahead.find((p, i) => i && p.sandboxes < ahead[i - 1].sandboxes), far = x[2] - x[0] > 20 * 3600e3;
    const peak = (k) => Math.max(...pts.map((p) => p[k])), last = LAST[minutes], who = on.length === 1 ? on[0].name : plural(on.length, 'machine');
    const from = silent ? `${who}, ${silent === on.length ? 'load' : num(silent)} not reported` : who, use = (v) => (known.length ? v : '—');
    const series = (used, booked, f = (v) => v) => ({ x, gap, far, used: pts.map((p) => [p.t, f(p[used])]),
      booked: booked && pts.map((p) => [p.t, f(p[booked])]), ahead: ahead.map((p) => [p.t, f(p[booked || used])]) });

    cpu.set({ ...series('cpu', 'vcpuBooked'), max: threads, sub: from, hero: use(num(now.cpu, 1)), of: `of ${num(threads)} threads`, facts: [
      ['Booked', `${num(now.vcpuBooked)} of ${num(sum('vcpuLent'))} vCPU`],
      ['Idle now', use(`${num(Math.max(threads - now.cpu, 0), 1)} threads`)],
      ['Spare work', `${num(sum('cpuSpare'), 1)} threads`],
      [`Peak, ${last}`, `${num(peak('cpu'), 1)} threads`]] });
    mem.set({ ...series('memoryMiB', 'memoryBookedMiB', gib), max: memory, sub: from, hero: use(num(gib(now.memoryMiB), 1)), of: `of ${num(memory)} GiB`, facts: [
      ['Booked', `${num(gib(now.memoryBookedMiB))} of ${num(gib(sum('memoryLentMiB')))} GiB`],
      ['Free now', use(`${num(memory - gib(now.memoryMiB), 1)} GiB`)],
      ['Next to free up', next ? `${num(gib(ahead[0].memoryBookedMiB - next.memoryBookedMiB))} GiB at ${clock(next.t, far)}` : 'None in range'],
      [`Peak, ${last}`, `${num(gib(peak('memoryMiB')), 1)} GiB`]] });
    boxes.set({ ...series('sandboxes'), max: 4, whole: true, sub: who, hero: num(now.sandboxes), of: 'running', facts: [
      ['Waiting (all machines)', num(data.waiting)],
      ['Tasks running', num(now.tasks)],
      [`Started, ${last}`, num(data.started)],
      [`Task starts, ${last}`, num(data.tasksStarted)]] });

    const open = !!below.querySelector('details[open]');
    patch(below, [all, data.points.at(-1)?.at, minutes, node], () => [
      all.length ? section({ title: 'Machines', body: table({ rows: all, onRow: (n) => ctx.nav(`/nodes/${encodeURIComponent(n.id)}`), cols: [
        { label: 'Name', render: (n) => h('a.primary-cell', { href: `/nodes/${encodeURIComponent(n.id)}` }, n.name) },
        { label: 'CPU threads in use', render: (n) => (n.known ? usage(Math.round(n.cpu), n.threads, '', 'CPU threads in use') : h('span.faint', 'Not reported')) },
        { label: 'Memory in use', render: (n) => (n.known ? usage(Math.round(gib(n.memoryMiB)), Math.round(gib(n.memoryTotalMiB)), 'GiB', 'Memory in use') : h('span.faint', 'Not reported')) },
        { label: 'vCPU booked', render: (n) => usage(n.vcpuBooked, n.vcpuLent, '', 'vCPU booked') },
        { label: 'Sandboxes', cls: 'num', render: (n) => num(n.sandboxes) },
        { label: 'Tasks', cls: 'num', render: (n) => num(n.tasks) },
      ] }) }) : empty({ title: 'No machines online', text: 'Usage appears when a machine connects.' }),
      h('details.more', { open, style: { marginTop: '24px' } }, h('summary', icon('chevron', 'sm'), 'History table'), table({ rows: [...pts].reverse(), cols: [
        { label: 'Time', render: (p) => dateTime(p.t) },
        { label: 'Threads in use', cls: 'num', render: (p) => num(p.cpu, 1) },
        { label: 'vCPU booked', cls: 'num', render: (p) => num(p.vcpuBooked) },
        { label: 'Memory in use (GiB)', cls: 'num', render: (p) => num(gib(p.memoryMiB), 1) },
        { label: 'Memory booked (GiB)', cls: 'num', render: (p) => num(gib(p.memoryBookedMiB)) },
        { label: 'Sandboxes', cls: 'num', render: (p) => num(p.sandboxes, 1) },
        { label: 'Tasks', cls: 'num', render: (p) => num(p.tasks, 1) },
      ] }))]);
  }

  await load();
  every(5000, load, ctx.signal);
}

const NS = 'http://www.w3.org/2000/svg';
const s = (tag, attrs, ...kids) => { const el = document.createElementNS(NS, tag); for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v); el.append(...kids); return el; };

// A card with a big number, facts and a chart whose time runs past now. set(data) redraws it and keeps the crosshair.
// data: {x: [from, now, until], used, booked, ahead: [[t, v], …], max, hero, of, sub, facts}
function timeline(title, color, { used, booked, ahead, unit, bookedUnit = unit, dp }) {
  const sub = h('small'), hero = h('div.hero'), facts = h('dl'), id = `fill${color}`;
  const plot = h('div.timeline', { tabindex: '0', role: 'img' }), tip = h('div.tip', { hidden: true });
  const key = (cls, text) => h('span', s('svg', { viewBox: '0 0 20 8' }, s('path', { class: cls, d: 'M1,4H19' })), text);
  const el = h('section.stat-card', h('div.top', h('div', h('h2', title, sub), hero), facts), plot,
    h('div.legend', key('used', used), booked ? key('booked', booked) : null, key(booked ? 'booked ahead' : 'used ahead', ahead)));
  el.style.setProperty('--c', `var(${color})`);
  const val = (v, u = unit) => `${num(v, dp)}${u && ` ${u}`}`;
  let d = null, W = 0, mark = null, show = () => {};

  function draw() {
    if (!d || !W) return;
    const H = W < 560 ? 200 : 260, top = 24, bottom = 26, left = 44, right = 4, [x0, now, x1] = d.x;
    const yMax = niceMax(Math.max(d.max || 0, ...d.used.map((p) => p[1]), ...(d.booked || []).map((p) => p[1]), 1), d.whole);
    const X = (t) => left + ((t - x0) / (x1 - x0)) * (W - left - right), Y = (v) => top + (1 - v / yMax) * (H - top - bottom);
    const xy = ([t, v]) => `${X(t).toFixed(1)},${Y(v).toFixed(1)}`;
    const runs = (pts) => { // a machine was away: no line across the gap
      const out = [];
      for (const p of pts) { if (!out.length || p[0] - out.at(-1).at(-1)[0] > d.gap) out.push([]); out.at(-1).push(p); }
      return out;
    };
    const line = (run) => `M${run.map(xy).join('L')}`;
    // What is booked changes at once, when a sandbox stops.
    const steps = d.ahead.map(([t, v], i) => (i ? `H${X(t).toFixed(1)}V${Y(v).toFixed(1)}` : `M${xy([t, v])}`)).join('') + `H${X(x1).toFixed(1)}`;
    const cross = s('line', { class: 'cross', y1: top, y2: H - bottom, visibility: 'hidden' }), dot = s('circle', { class: 'dot', r: 4.5, visibility: 'hidden' });
    const times = ticks(x0, x1, W < 560 ? 3 : 7), end = d.used.at(-1), nx = X(now);
    const svg = s('svg', { class: 'plot', viewBox: `0 0 ${W} ${H}`, height: H, 'aria-hidden': 'true' },
      s('defs', {}, s('linearGradient', { id, x1: 0, x2: 0, y1: 0, y2: 1 },
        s('stop', { offset: 0, 'stop-color': `var(${color})`, 'stop-opacity': .32 }), s('stop', { offset: 1, 'stop-color': `var(${color})`, 'stop-opacity': .02 }))),
      ...[0, yMax / 2, yMax].flatMap((v) => [s('line', { class: 'grid-line', x1: left, x2: W - right, y1: Y(v), y2: Y(v) }),
        s('text', { class: 'axis-text', x: left - 8, y: Y(v) + 4, 'text-anchor': 'end' }, num(v, 1))]),
      ...times.map((t) => s('text', { class: 'axis-text', x: Math.min(Math.max(X(t), left + 14), W - 20), y: H - 6, 'text-anchor': 'middle' },
        new Date(t).toLocaleString(undefined, x1 - x0 > 3 * 86400e3 ? { weekday: 'short', day: 'numeric' } : { hour: '2-digit', minute: '2-digit' }))),
      ...runs(d.used).filter((r) => r.length > 1).flatMap((r) => [
        s('path', { d: `${line(r)}L${X(r.at(-1)[0]).toFixed(1)},${Y(0)}L${X(r[0][0]).toFixed(1)},${Y(0)}Z`, fill: `url(#${id})` }), s('path', { class: 'used', d: line(r) })]),
      ...(d.booked ? runs(d.booked).filter((r) => r.length > 1).map((r) => s('path', { class: 'booked', d: line(r) })) : []),
      s('path', { class: d.booked ? 'booked ahead' : 'used ahead', d: steps }),
      s('line', { class: 'now', x1: nx, x2: nx, y1: top - 6, y2: H - bottom }), s('text', { class: 'axis-text', x: nx, y: top - 12, 'text-anchor': 'middle' }, 'Now'),
      s('circle', { class: 'dot live', cx: nx, cy: Y(end[1]), r: 4.5 }), s('circle', { class: 'dot', cx: nx, cy: Y(end[1]), r: 4.5 }), cross, dot);

    // The crosshair stands at a sample, or ahead of now at any time.
    show = (t) => {
      mark = t;
      const hide = t == null;
      for (const e of [cross, dot]) e.setAttribute('visibility', hide ? 'hidden' : 'visible');
      tip.hidden = hide;
      if (hide) return;
      t = Math.min(Math.max(t, x0), x1);
      let v, text;
      if (t > now) {
        v = d.ahead.findLast((p) => p[0] <= t)?.[1] ?? 0;
        text = [h('b', `${val(v, bookedUnit)} ${booked ? 'booked' : 'running'}`), h('div.faint', `${clock(t, true)} if nothing new starts`)];
      } else {
        const i = d.used.reduce((b, p, j) => (Math.abs(p[0] - t) < Math.abs(d.used[b][0] - t) ? j : b), 0);
        [t, v] = d.used[i];
        text = [h('b', val(v)), d.booked ? h('div', `${val(d.booked[i][1], bookedUnit)} booked`) : null, h('div.faint', clock(t, true))];
      }
      cross.setAttribute('x1', X(t)); cross.setAttribute('x2', X(t)); dot.setAttribute('cx', X(t)); dot.setAttribute('cy', Y(v));
      tip.replaceChildren(...text.filter(Boolean));
      tip.style.left = `${Math.min(W - 90, Math.max(90, X(t)))}px`; tip.style.top = `${Math.max(64, Y(v) - 10)}px`;
    };
    svg.addEventListener('pointermove', (e) => { const b = svg.getBoundingClientRect(); show(x0 + ((e.clientX - b.left) * (W / b.width) - left) / (W - left - right) * (x1 - x0)); });
    svg.addEventListener('pointerleave', () => show(null));
    plot.setAttribute('aria-label', `${title} over time: ${val(end[1])} now. Use the left and right arrows to check other times.`);
    plot.replaceChildren(svg, tip);
    if (mark != null) show(mark);
  }
  plot.addEventListener('keydown', (e) => {
    const by = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
    if (!by || !d) return;
    e.preventDefault();
    show(Math.min(Math.max((mark ?? d.x[1]) + by * (d.x[2] - d.x[0]) / 60, d.x[0]), d.x[2]));
  });
  plot.addEventListener('blur', () => show(null));
  new ResizeObserver(([e]) => { const w = Math.round(e.contentRect.width); if (w && w !== W) { W = w; draw(); } }).observe(plot);

  return { el, set(next) {
    d = next;
    sub.textContent = d.sub;
    hero.replaceChildren(d.hero, h('small', d.of));
    patch(facts, d.facts, () => d.facts.map(([k, v]) => h('div', h('dt', k), h('dd', v))));
    draw();
  } };
}

// Round clock times, at most n of them.
function ticks(from, to, n) {
  const step = [5, 10, 15, 30, 60, 120, 180, 360, 720, 1440, 2880].map((m) => m * 60e3).find((m) => (to - from) / m <= n) || 2 * 86400e3;
  const zone = new Date(from).getTimezoneOffset() * 60e3, out = [];
  for (let t = Math.ceil((from - zone) / step) * step + zone; t <= to; t += step) out.push(t);
  return out;
}
// The top of the y axis: a readable value whose half is one, too.
function niceMax(v, whole) {
  const p = 10 ** Math.floor(Math.log10(v));
  return [1, 1.2, 1.6, 2, 2.4, 3, 4, 5, 6, 8, 10].map((m) => m * p).find((m) => m >= v && (!whole || m % 2 === 0)) || v;
}
