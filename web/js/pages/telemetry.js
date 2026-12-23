// Telemetry: does your OpenTelemetry collector get the sandbox metrics and events (OTLP/HTTP JSON), and where is it?
import { h, icon, btn, time, every, patch } from '../dom.js';
import { api, isMissing } from '../api.js';
import { pageHead, section, facts, status, table, field, loading, errorBox, empty, toast, toastErr, confirmDialog } from '../ui.js';

const METRICS = [
  ['boat.account.sandboxes.active', 'Active sandboxes, and .limit when the server caps them'],
  ['boat.account.credit.balance', 'Credit balance in seconds of a default sandbox, when credits are enforced'],
  ['boat.sandbox.cpu.utilization', 'CPU busy share, 0 to 1'],
  ['boat.sandbox.memory.usage', 'Memory used in bytes, plus .utilization'],
  ['boat.sandbox.io.pressure', 'IO pressure, 60 s average'],
  ['boat.sandbox.filesystem.usage', 'Disk used in bytes, plus .utilization, when the guest reports it'],
];
const BREAK = { overflowWrap: 'anywhere' };

export default async function (ctx) {
  ctx.title('Telemetry');
  const state = h('div'), form = h('div', loading());
  ctx.root.append(pageHead({ title: 'Telemetry' }), h('div.stack.loose', state, form));
  let loaded = false, drawn = 0;

  async function load() {
    const before = drawn;
    try {
      const { telemetry: t } = await api.get('/telemetry', undefined, { signal: ctx.signal });
      if (loaded) return drawn === before && drawState(t); // polling: leave the form alone, and drop an answer older than your last change
      loaded = true;
      draw(t);
      ctx.root.lastChild.append(sent());
    } catch (e) {
      if (e.name === 'AbortError' || loaded) return;
      form.replaceChildren(isMissing(e) ? empty({ title: 'Telemetry export is not available', text: 'This server does not have the OpenTelemetry feature.' }) : errorBox(e, load));
    }
  }
  function draw(t, test) { drawn++; drawState(t); form.replaceChildren(formSection(t, test)); }

  const drawState = (t) => { state.hidden = !t; patch(state, t || null, () => (t ? stateSection(t) : null)); };
  function stateSection(t) {
    const err = t.lastError;
    return section({
      title: 'Collector', actions: btn('Disconnect…', { size: 'sm', kind: 'danger', onClick: () => disconnect(t) }),
      body: [
        err ? h('div.notice.err', { role: 'alert', style: { marginBottom: '12px' } }, icon('alert'), h('div', { style: { minWidth: 0 } },
          h('b', err.status && !err.message?.startsWith('HTTP') ? `Export failed: HTTP ${err.status}` : 'Export failed'), err.at ? [', ', time(err.at)] : null,
          err.message ? h('div', { style: BREAK }, err.message) : null)) : null,
        facts([
          ['Endpoint', h('code', t.endpoint)],
          ['Last export', t.lastExportAt ? time(t.lastExportAt) : err ? h('span.faint', 'none yet') : status('busy', 'waiting for the first one')],
          ['Headers', t.headers?.length ? h('span.tags', t.headers.map((n) => h('span.tag', n))) : null],
          ['Connected', time(t.createdAt)],
        ])],
    });
  }

  function formSection(t, test) {
    const endpoint = h('input.input.mono', { type: 'url', value: t?.endpoint || '', placeholder: 'http://otel-collector.lan:4318', autocomplete: 'off', required: true });
    const rows = h('div.stack', { style: { gap: '8px' } });
    const addRow = (name = '', existing = false) => {
      const n = h('input.input.mono', { value: name, placeholder: 'Header name', 'aria-label': 'Header name', autocomplete: 'off', maxlength: 128 });
      const v = h('input.input.mono', { type: 'password', placeholder: existing ? 'Re-enter value' : 'Value', 'aria-label': `Value of ${name || 'header'}`, autocomplete: 'new-password', maxlength: 8192 });
      n.addEventListener('input', () => v.setAttribute('aria-label', `Value of ${n.value || 'header'}`));
      const row = h('div.row', n, v, btn('', { kind: 'ghost', ico: 'x', title: 'Remove header', onClick: () => { row.remove(); if (!rows.children.length) hint.hidden = true; } }));
      row._n = n; row._v = v;
      rows.append(row);
      return n;
    };
    for (const n of t?.headers || []) addRow(n, true);
    const hint = h('div.hint', { hidden: !t?.headers?.length }, 'Values are stored encrypted and never shown again. Enter every value again when you save.');
    const result = h('div', { role: 'status' }, test ? h('div.notice', { class: test.ok ? 'ok' : 'err' }, icon(test.ok ? 'check' : 'alert'), h('div', { style: { minWidth: 0 } },
      h('b', test.ok ? 'Test export succeeded' : 'Saved, but the test export failed'), test.status && !test.message?.startsWith('HTTP') ? `, HTTP ${test.status}` : '',
      test.message ? h('div', { style: BREAK }, test.message) : null)) : null);
    const save = btn(t ? 'Save and test' : 'Connect and test', { kind: 'primary', type: 'submit' });
    const el = h('form.form', { novalidate: true },
      field('Endpoint', endpoint, ['Base URL of the collector. The server adds ', h('code', '/v1/metrics'), ' and ', h('code', '/v1/logs'), '. http:// and LAN addresses work.']),
      h('div.field', h('span.label', 'Headers'), h('div.hint', 'Sent with every export, for example an authorization token.'), rows, hint,
        h('div', { style: { marginTop: '4px' } }, btn('Add header', { size: 'sm', onClick: () => { addRow().focus(); } }))),
      result, h('div.row', save));
    el.addEventListener('submit', async (e) => {
      e.preventDefault();
      result.replaceChildren();
      const headers = {};
      try {
        if (!/^https?:\/\/.+/.test(endpoint.value.trim())) { endpoint.focus(); throw new Error('Enter an http:// or https:// URL.'); }
        for (const r of rows.children) {
          const n = r._n.value.trim(), v = r._v.value;
          if (!n && !v) continue;
          if (!n) { r._n.focus(); throw new Error('Every header needs a name.'); }
          if (!v) { r._v.focus(); throw new Error(`Enter the value of ${n}.`); }
          if (n in headers) { r._n.focus(); throw new Error(`${n} is listed twice.`); }
          headers[n] = v;
        }
      } catch (err) { result.append(h('div.notice.err', icon('alert'), h('div', err.message))); return; }
      save.disabled = true; save.prepend(h('span.spinner'));
      try {
        const r = await api.put('/telemetry', { endpoint: endpoint.value.trim(), headers });
        draw(r.telemetry, r.test || {});
      } catch (err) { toastErr(err); save.disabled = false; save.querySelector('.spinner')?.remove(); }
    });
    return section({ title: t ? 'Change the collector' : 'Connect a collector', hint: t ? null : 'Nothing is sent until you connect an OpenTelemetry collector (OTLP over HTTP, JSON).', body: el });
  }

  const sent = () => section({ title: 'What is sent', body: [
    facts([
      ['Metrics', h('span', 'Every 60 seconds to ', h('code', '/v1/metrics'), ', from running sandboxes with monitoring on. If the collector is down, up to 10 minutes are kept and sent in order.')],
      ['Events', h('span', 'One log record to ', h('code', '/v1/logs'), ' when a sandbox is ready, hydrated, stopped or recovered (INFO), degraded (WARN) or in error (ERROR). Failed sends are retried like webhooks.')],
      ['Resource', h('span', h('code', 'service.name=crowdvm'), ', with the id, name and size of the sandbox.')],
      ['Never sent', 'Traces, commands, files and AI conversations.'],
    ]),
    h('div', { style: { marginTop: '16px' } }, table({ rows: METRICS, cols: [
      { label: 'Metric', render: ([n]) => h('code', { style: BREAK }, n) },
      { label: 'Meaning', name: '', cls: 'wrap', render: ([, d]) => h('span.muted', d) },
    ] }))] });

  async function disconnect(t) {
    if (!(await confirmDialog({ title: 'Disconnect telemetry?', desc: `Stops exporting to ${t.endpoint} and drops anything not yet sent.`, confirm: 'Disconnect', danger: true }))) return;
    try { await api.del('/telemetry'); toast('Telemetry disconnected'); draw(null); } catch (e) { toastErr(e); }
  }

  await load();
  every(15000, load, ctx.signal);
}
