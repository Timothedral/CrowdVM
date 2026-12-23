// API explorer: the server's own OpenAPI document (/api/v1/openapi.json, generated from its route table) with a form
// that sends real requests as the signed-in user (session cookie + CSRF header). ?op=GET /path picks one, ?sandbox= fills its id.
import { h, icon, btn, bytes, copy } from '../dom.js';
import { request, errText } from '../api.js';
import { pageHead, facts, status, searchBox, loading, errorBox, empty, confirmDialog, copyBtn, toast, toastErr } from '../ui.js';

const METHODS = ['get', 'post', 'put', 'patch', 'delete'];
const LIMIT = 512 * 1024; // of a streamed answer
let specCache = null;

const method = (m) => h('span.method', { class: m.toLowerCase() }, m === 'DELETE' ? 'DEL' : m);
const more = (label, ...kids) => h('details.more', h('summary', icon('chevron', 'sm'), label), h('div.stack', kids));
const failed = (e) => h('div.notice.err', { role: 'alert' }, icon('alert'), h('div', errText(e)));

// Every operation of the document, sorted by its first path segment.
function operations(spec) {
  const base = new URL(spec.servers?.[0]?.url || '/api/v1', location.origin).pathname.replace(/\/$/, '');
  return Object.entries(spec.paths || {}).flatMap(([path, item]) => METHODS.filter((m) => item[m]).map((m) => ({
    key: `${m.toUpperCase()} ${path}`, method: m.toUpperCase(), path, op: item[m],
    base: item.servers ? '' : base, // a path with its own server is not under /api/v1
    params: [...(item.parameters || []), ...(item[m].parameters || [])],
    group: path.split('/')[1] || '/', ext: !!item[m]['x-crowdvm-extension'] || (item[m].tags || []).includes('CrowdVM'),
  }))).sort((a, b) => a.group.localeCompare(b.group) || a.path.localeCompare(b.path) || METHODS.indexOf(a.method.toLowerCase()) - METHODS.indexOf(b.method.toLowerCase()));
}

export default async function (ctx) {
  ctx.title('API explorer');
  const root = h('div', loading());
  ctx.root.append(pageHead({
    title: 'API explorer',
    meta: [['Requests run for real, as you. Scripts and agents use an ', h('a', { href: '/keys' }, 'API key'), '.']],
    actions: [
      h('a.btn', { href: '/openapi/crowdvm-v1.yaml', download: 'crowdvm-v1.yaml', 'data-native': '' }, 'Download YAML'),
      h('a.btn', { href: '/api/v1/openapi.json', target: '_blank', rel: 'noopener' }, 'Open JSON'),
    ],
  }), root);

  async function load() {
    try {
      specCache ||= await request('GET', '/api/v1/openapi.json', undefined, { signal: ctx.signal });
      explorer(ctx, root, operations(specCache));
    } catch (e) { if (e.name !== 'AbortError') root.replaceChildren(errorBox(e, load)); }
  }
  await load();
}

function explorer(ctx, root, ops) {
  if (!ops.length) return root.replaceChildren(empty({ title: 'No operations', text: 'The server published an empty API description.' }));
  let q = '', selected = ops.find((o) => o.key === ctx.query.get('op')) || ops.find((o) => o.key === 'GET /sandboxes') || ops[0];
  const list = h('nav.ops', { 'aria-label': 'Operations' }), detail = h('div.op-detail');
  root.replaceChildren(h('div.explorer',
    h('div.ops-pane', h('div.ops-search', searchBox('Filter by path, summary or scope', (v) => { q = v; drawList(); })), list), detail));

  function drawList() {
    const groups = new Map();
    for (const o of ops) {
      if (q && !`${o.key} ${o.op.summary || ''} ${o.op['x-crowdvm-action'] || ''}`.toLowerCase().includes(q)) continue;
      groups.set(o.group, [...(groups.get(o.group) || []), o]);
    }
    list.replaceChildren(...[...groups].map(([g, items]) => h('div.ops-group', h('div.nav-label', g), items.map((o) =>
      h('a.op', { href: `?op=${encodeURIComponent(o.key)}`, 'aria-current': o === selected ? 'true' : null, title: `${o.path}\n${o.op.summary || ''}`,
        onclick: (e) => { if (e.metaKey || e.ctrlKey || e.shiftKey) return; e.preventDefault(); select(o); } },
      method(o.method), h('span.truncate', o.path.replace(/^\/[^/]+/, '') || `/${o.group}`))))));
    if (!groups.size) list.append(empty({ title: 'No matches', text: 'No operation matches this filter.' }));
  }

  function select(o) {
    inFlight?.abort();
    selected = o;
    history.replaceState(history.state, '', `${location.pathname}?op=${encodeURIComponent(o.key)}`);
    drawList();
    detail.replaceChildren(...operation(o, ctx));
    list.querySelector('[aria-current]')?.focus({ preventScroll: true });
    if (matchMedia('(max-width: 860px)').matches || detail.getBoundingClientRect().top < 0) detail.scrollIntoView({ block: 'start' });
  }

  drawList();
  detail.replaceChildren(...operation(selected, ctx));
  const cur = list.querySelector('[aria-current]'); // scroll the list only, never the page
  if (cur) list.scrollTop = cur.offsetTop - list.clientHeight / 2;
}

let inFlight = null; // the request that runs: it ends with its operation or page

// One operation: what it is, the form to send it, and the answer.
function operation(o, ctx) {
  const inputs = new Map(), out = h('div.op-out', { 'aria-live': 'polite' });
  const rows = (ps) => ps.map((p) => {
    const el = h('input.input.mono', { placeholder: p.schema?.type || 'string', 'aria-label': `${p.in} parameter ${p.name}`, spellcheck: 'false', autocomplete: 'off' });
    if (p.in === 'path' && /sandbox/i.test(p.name) && ctx.query.get('sandbox')) el.value = ctx.query.get('sandbox');
    inputs.set(p, el);
    return h('div.param', h('span.param-name', h('code', p.name), h('span.faint.small', p.in === 'path' ? 'in the path' : p.in + (p.required ? ', required' : ''))), el);
  });
  const must = o.params.filter((p) => p.in === 'path' || p.required), optional = o.params.filter((p) => !must.includes(p));
  const body = o.op.requestBody ? h('textarea.textarea.mono', { rows: 6, spellcheck: 'false', 'aria-label': 'Request body (JSON)' }, '{\n  \n}') : null;

  function build() {
    let path = o.path;
    const query = [], headers = {};
    for (const [p, el] of inputs) {
      const v = p.in === 'path' ? el.value.trim() : el.value;
      if (!v) { if (must.includes(p)) { el.focus(); throw new Error(`Fill in ${p.name}.`); } continue; }
      if (p.in === 'path') path = path.replace(`{${p.name}}`, encodeURIComponent(v));
      else if (p.in === 'query') query.push([p.name, v]);
      else headers[p.name] = v;
    }
    const url = new URL(o.base + path, location.origin);
    for (const [k, v] of query) url.searchParams.set(k, v);
    if (!body) return { url, headers };
    try { return { url, headers, body: body.value.trim() ? JSON.parse(body.value) : {} }; } catch (e) { throw new Error(`The body is not valid JSON: ${e.message}`); }
  }

  let ctl = null;
  const send = btn('Send', { kind: 'primary', type: 'submit' });
  async function run() {
    if (ctl) return ctl.abort();
    let req;
    try { req = build(); } catch (e) { out.replaceChildren(failed(e)); return; }
    if (o.method === 'DELETE' && !(await confirmDialog({ title: 'Send this DELETE?', desc: `DELETE ${req.url.pathname}${req.url.search} runs for real and may delete data.`, confirm: 'Send', danger: true }))) return;
    const mine = ctl = new AbortController();
    ctx.signal.addEventListener('abort', () => mine.abort(), { signal: mine.signal });
    inFlight = mine;
    send.textContent = 'Cancel';
    out.replaceChildren(h('div.row.faint', h('span.spinner'), 'Waiting for the server…'));
    const t0 = performance.now();
    try {
      const res = await fetch(req.url, {
        method: o.method, credentials: 'same-origin', signal: mine.signal,
        headers: { Accept: 'application/json, application/x-ndjson;q=0.9, */*;q=0.5', ...(o.method !== 'GET' ? { 'X-CrowdVM-CSRF': '1' } : {}),
          ...(req.body !== undefined ? { 'Content-Type': 'application/json' } : {}), ...req.headers },
        body: req.body !== undefined ? JSON.stringify(req.body) : undefined,
      });
      const pre = h('pre.code.op-body', { tabindex: '0' }), type = res.headers.get('content-type') || '', id = res.headers.get('x-request-id');
      out.replaceChildren(h('div.row.wrap', status(res.ok ? 'ok' : res.status >= 500 ? 'err' : 'warn', `${res.status} ${res.statusText}`),
        h('span.small.faint.grow', [`${Math.round(performance.now() - t0)} ms`, type.split(';')[0], id].filter(Boolean).join(' · ')),
        btn('', { size: 'sm', kind: 'ghost', ico: 'copy', title: 'Copy response', onClick: () => copy(pre.textContent).then(() => toast('Copied')) })), pre);
      if (/json/.test(type) && !/ndjson/.test(type)) {
        const text = await res.text();
        try { pre.textContent = JSON.stringify(JSON.parse(text), null, 2); } catch { pre.textContent = text; }
      } else if (/^(image|audio|video|application\/(octet-stream|zip|gzip|x-tar))/.test(type)) {
        pre.textContent = `${bytes((await res.blob()).size)} of ${type}`;
      } else if (res.body) {
        // Text and NDJSON streams: show frames as they arrive (Cancel stops the stream).
        const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
        for (let r = await reader.read(); !r.done; r = await reader.read()) {
          pre.append(r.value);
          if (pre.textContent.length > LIMIT) { pre.append('\n… (cut at 512 KB)'); mine.abort(); break; }
        }
      }
    } catch (e) {
      if (e.name !== 'AbortError') out.replaceChildren(failed(e));
      else if (!out.querySelector('pre')) out.replaceChildren(h('p.faint', 'Cancelled.'));
    } finally {
      ctl = null;
      send.textContent = 'Send';
    }
  }
  async function curl() {
    let r;
    try { r = build(); } catch (e) { return toastErr(e); }
    const q = (s) => `'${s.replace(/'/g, "'\\''")}'`;
    const parts = [`curl -X ${o.method} ${q(r.url.href)}`, '-H "Authorization: Bearer $CROWDVM_API_KEY"', ...Object.entries(r.headers).map(([k, v]) => `-H ${q(`${k}: ${v}`)}`)];
    if (r.body !== undefined) parts.push("-H 'Content-Type: application/json'", `-d ${q(JSON.stringify(r.body))}`);
    await copy(parts.join(' \\\n  '));
    toast('curl command copied');
  }

  const scope = o.op['x-crowdvm-action'], raw = JSON.stringify(o.op, null, 2);
  return [
    h('h2.op-title', o.op.summary || o.op.operationId || o.key),
    h('div.op-head', method(o.method), h('code.op-path', o.base + o.path)),
    o.op.description ? h('p.muted', o.op.description) : null,
    facts([
      ['Key scope', scope === 'session' ? 'none, works only when signed in to the dashboard' : scope ? h('code', scope) : null],
      ['Origin', o.ext ? 'CrowdVM extension' : 'compatible with Boat’s API'],
      ['Status', o.op.deprecated ? status('warn', 'deprecated') : null],
    ]),
    h('form.stack', { novalidate: true, style: { marginTop: '8px' }, onsubmit: (e) => { e.preventDefault(); run(); } },
      rows(must),
      optional.length ? more(`Optional parameters (${optional.length})`, rows(optional)) : null,
      body ? h('div.field', h('span.label', 'JSON body'), body) : null,
      h('div.row.wrap', send, btn('Copy as curl', { onClick: curl }), o.method === 'GET' ? null : h('span.small.faint', 'This can change data on the server.'))),
    out,
    more('OpenAPI definition', h('div.row.end', copyBtn(raw, 'Copy definition')), h('pre.code', raw)),
  ].filter(Boolean);
}
