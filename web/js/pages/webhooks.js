// Webhooks: signed POSTs when a sandbox changes state. The list says whether the last one arrived.
import { h, icon, btn, time, plural } from '../dom.js';
import { api } from '../api.js';
import { pageHead, section, facts, status, table, loading, errorBox, modal, field, toast, toastErr, confirmDialog, secretDialog, menuButton, empty, copyBtn } from '../ui.js';
import { nameButton } from './environment.js';

const EVENTS = [
  ['sandbox.ready', 'Ready', 'Booted and accepting commands.'],
  ['sandbox.archived', 'Stopped', 'Disk saved, machine off.'],
  ['sandbox.error', 'Error', 'Failed to start or crashed.'],
  ['sandbox.hydrated', 'Hydrated', 'Every file of a resumed snapshot is on disk.'],
  ['sandbox.degraded', 'Degraded', 'Its node lost contact.'],
  ['sandbox.recovered', 'Recovered', 'Reachable again.'],
];
const eventName = (e) => EVENTS.find(([v]) => v === e)?.[1].toLowerCase() || e;
const BREAK = { overflowWrap: 'anywhere' };

export default async function (ctx) {
  ctx.title('Webhooks');
  const body = h('div', loading());
  let loaded = false;
  ctx.root.append(pageHead({ title: 'Webhooks', actions: btn('Add webhook', { kind: 'primary', onClick: () => edit(), attrs: { 'data-create': '' } }) }), body);

  async function load() {
    try {
      const webhooks = (await api.get('/webhooks', undefined, { signal: ctx.signal })).webhooks || [];
      loaded = true;
      const last = new Map(await Promise.all(webhooks.map((w) => api.get(`/webhooks/${w.id}/deliveries`, { limit: 1 }, { signal: ctx.signal }).then((r) => [w, r.deliveries?.[0] || 'none'], () => [w, null]))));
      const bad = (w) => last.get(w)?.status === 'failed';
      webhooks.sort((a, b) => bad(b) - bad(a));
      body.replaceChildren(table({
        rows: webhooks,
        emptyEl: empty({ title: 'No webhooks yet', text: 'The server sends a signed JSON event to your URL when a sandbox starts, stops or fails.', action: btn('Add webhook', { kind: 'primary', onClick: () => edit() }) }),
        cols: [
          { label: 'Webhook', render: (w) => [nameButton(w.name || w.url, () => deliveries(w)), w.name ? h('span.sub', { style: BREAK }, w.url) : null] },
          { label: 'Events', cls: 'wrap', render: (w) => h('span.muted', (w.events || []).map(eventName).join(', ')) },
          { label: 'Last delivery', render: (w) => { const d = last.get(w); return !d ? null : d === 'none' ? h('span.faint', 'none yet') : d.status === 'delivered' ? h('span.muted', time(d.createdAt)) : [state(d), h('span.sub', time(d.createdAt))]; } },
          { label: 'Changed', cls: 'hide-md', render: (w) => h('span.muted', time(w.updatedAt)) },
          { label: '', cls: 'act', render: (w) => menuButton([
            { label: 'Deliveries…', onClick: () => deliveries(w) }, { label: 'Send test event', onClick: () => test(w) },
            { label: 'Edit…', onClick: () => edit(w) }, { label: 'Rotate secret…', onClick: () => rotate(w) },
            '-', { label: 'Delete…', danger: true, onClick: () => remove(w) },
          ], { title: `Actions for ${w.name || w.url}` }) },
        ],
      }), webhooks.length ? h('div', { style: { marginTop: '32px' } }, receiving()) : '');
    } catch (e) { if (e.name !== 'AbortError') loaded ? toastErr(e) : body.replaceChildren(errorBox(e, load)); }
  }

  // What the receiving server has to do.
  const receiving = () => section({ title: 'Receive events', body: facts([
    ['Check the signature', h('span', h('code', 'X-CrowdVM-Signature: v1=<hex>'), ' is the HMAC-SHA256 of ', h('code', { style: BREAK }, '<delivery>.<timestamp>.<raw body>'), ' with the webhook’s secret.')],
    ['Its parts', h('span', h('code', 'X-CrowdVM-Delivery'), ' is the event id, ', h('code', 'X-CrowdVM-Timestamp'), ' is in unix seconds. Reject old timestamps and repeated event ids.')],
    ['Answer', '2xx within 5 seconds. Redirects are not followed.'],
    ['Retries', 'Up to 8 attempts over about 3 hours, with longer and longer breaks.'],
  ]) });

  function edit(w) {
    const name = h('input.input', { value: w?.name || '', placeholder: 'Slack relay', maxlength: 100 });
    const url = h('input.input.mono', { value: w?.url || '', placeholder: 'http://ci.lan:8080/hooks/crowdvm', type: 'url' });
    const evs = h('div.fields', { style: { gap: '12px 16px' } }, EVENTS.map(([v, l, d]) => h('label.check', h('input', { type: 'checkbox', value: v, checked: w ? w.events.includes(v) : ['sandbox.ready', 'sandbox.archived', 'sandbox.error'].includes(v) }), h('div', h('div.t', l), h('div.d', d)))));
    modal({
      title: w ? 'Edit webhook' : 'Add webhook', wide: true, submit: true,
      body: h('div.stack', { style: { gap: '16px' } }, field('Name', name), field('URL', url, 'Any http(s) URL the server can reach on your LAN or tailnet.'), h('div.field', h('span.label', 'Events'), evs)),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: w ? 'Save' : 'Add webhook', kind: 'primary', submit: true, onClick: async () => {
        const events = [...evs.querySelectorAll('input:checked')].map((i) => i.value);
        if (!/^https?:\/\/.+/.test(url.value.trim())) throw new Error('Enter an http:// or https:// URL.');
        if (!events.length) throw new Error('Pick at least one event.');
        const b = { name: name.value.trim() || null, url: url.value.trim(), events };
        if (w) { await api.patch(`/webhooks/${w.id}`, b); toast('Webhook saved'); }
        else { const r = await api.post('/webhooks', b); secretDialog({ title: 'Webhook added', desc: 'Use this secret to verify signatures.', secret: r.secret }); }
        load();
      } }],
    });
  }
  async function rotate(w) {
    if (!(await confirmDialog({ title: 'Rotate signing secret?', desc: 'Requests are signed with the new secret from now on.', confirm: 'Rotate' }))) return;
    try { const r = await api.post(`/webhooks/${w.id}/rotate`, {}); secretDialog({ title: 'New signing secret', secret: r.secret }); } catch (e) { toastErr(e); }
  }
  async function remove(w) {
    if (!(await confirmDialog({ title: 'Delete webhook?', desc: w.url, confirm: 'Delete', danger: true }))) return;
    try { await api.del(`/webhooks/${w.id}`); toast('Webhook deleted'); load(); } catch (e) { toastErr(e); }
  }
  async function test(w) {
    try {
      const { test: t = {} } = await api.post(`/webhooks/${w.id}/test`, {});
      const http = t.message?.startsWith('HTTP');
      modal({
        title: t.ok ? 'Test event delivered' : 'Test event failed', desc: w.url,
        body: h('div.stack',
          h('div.notice', { class: t.ok ? 'ok' : 'err' }, icon(t.ok ? 'check' : 'alert'), h('div', { style: { minWidth: 0 } }, h('b', http ? t.message : t.status ? `HTTP ${t.status}` : 'No answer'), t.message && !http ? h('div', { style: BREAK }, t.message) : null)),
          h('p.muted', 'A signed ', h('code', 'webhook.test'), ' event was sent once, without retries. In the deliveries it is ', h('code', { style: BREAK }, t.eventId || '—'), '.')),
        actions: [{ label: 'Deliveries…', onClick: () => { deliveries(w); return true; } }, { label: 'Close', kind: 'primary', onClick: () => true }],
      });
      load();
    } catch (e) { toastErr(e); }
  }

  // The delivery log. A row opens its payload right under it.
  function deliveries(w) {
    const box = h('div', loading()), open = h('tr', h('td', { colSpan: 5 }));
    let sel = null;
    modal({ title: 'Deliveries', desc: h('span', { style: BREAK }, w.name ? `${w.name} · ${w.url}` : w.url), wide: true, body: box,
      actions: [{ label: 'Refresh', onClick: async () => { await draw(); return false; } }, { label: 'Close', kind: 'primary', onClick: () => true }] });
    async function draw() {
      try {
        const rows = (await api.get(`/webhooks/${w.id}/deliveries`, { limit: 100 })).deliveries || [];
        const show = (d) => {
          sel = d; open.remove();
          box.querySelectorAll('tbody tr').forEach((tr, i) => { const on = rows[i] === d; tr.querySelector('button').setAttribute('aria-expanded', String(on)); if (on) { open.firstChild.replaceChildren(payload(d)); tr.after(open); } });
        };
        box.replaceChildren(rows.length ? h('p.small.faint', { style: { marginBottom: '8px' } }, 'Newest first, kept for 30 days.') : '', table({
          rows, onRow: (d) => show(sel === d ? null : d), rowLabel: (d) => `${d.event}, ${d.status}`,
          emptyEl: empty({ title: 'No deliveries yet', text: 'Events appear here when a sandbox changes state. Send a test event to try the URL.' }),
          cols: [
            { label: 'Event', render: (d) => nameButton(d.event, () => show(sel === d ? null : d)) },
            { label: 'Status', render: state },
            { label: 'HTTP', cls: 'num', render: (d) => d.httpStatus ?? h('span.faint', '—') },
            { label: 'Attempts', cls: 'num', render: (d) => `${d.attempts} / ${d.maxAttempts}` },
            { label: 'Last attempt', render: (d) => h('span.muted', time(d.lastAttemptAt)) },
          ],
        }));
        show(rows.find((d) => d.id === sel?.id) || rows[0] || null);
      } catch (e) { box.replaceChildren(errorBox(e, draw)); }
    }
    draw();
  }

  await load();
}

function state(d) {
  if (d.status === 'delivered') return status('', 'delivered');
  if (d.status === 'failed') return status('err', 'failed', d.error);
  return d.attempts > 0 ? status('warn', d.nextRetryAt ? ['retries ', time(d.nextRetryAt)] : 'retrying', d.error) : status('busy', 'pending');
}

function payload(d) {
  const json = JSON.stringify(d.payload, null, 2);
  return h('div.stack.tight', { style: { cursor: 'auto', paddingBottom: '8px' } },
    d.error ? h('div.notice.err', icon('alert'), h('div', { style: { ...BREAK, minWidth: 0 } }, d.error, d.attempts ? ` (${plural(d.attempts, 'attempt')})` : '')) : null,
    h('div.row.between', h('span.small.muted', 'Payload of ', h('code', { style: BREAK }, d.eventId)), copyBtn(json, 'Copy payload')),
    h('pre.code', { tabindex: '0', 'aria-label': 'Payload JSON', style: { maxHeight: '280px', whiteSpace: 'pre-wrap', ...BREAK } }, json));
}
