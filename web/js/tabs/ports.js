// Public URLs: expose a port of the sandbox through the server's reverse proxy.
import { h, btn, copy, patch } from '../dom.js';
import { api, isMissing } from '../api.js';
import { section, facts, table, field, toast, toastErr, confirmDialog, copyBtn, copyable, empty, checkbox, menuButton, modal, errorBox, loading } from '../ui.js';
import { blocked } from './tool.js';

export default async function (ctx, root) {
  const id = ctx.id;
  let rows = null, listSupported = true;
  const why = () => blocked(ctx.sb, 'expose ports');
  const list = h('div', loading());
  root.append(list, h('section.sec', { style: { marginTop: '32px' } }, h('div.sec-head', h('h2', 'Other ways in')), facts([
    ['On your computer', h('div', { style: { flex: '1 1 260px', maxWidth: '560px' } }, copyable(`crowdvm tunnel ${id} <port>`))],
    ['By host name', h('code', `${id}-<port>.<public domain>`)],
    ['By path', h('code', `${location.origin}/p/${id}/<port>/`)],
  ])));

  const host = (body) => api.post(`/sandboxes/${id}/host`, body);
  function expose() {
    const port = h('input.input.mono', { type: 'number', min: 1, max: 65535, placeholder: '3000' });
    const title = h('input.input', { placeholder: 'Optional, e.g. Storybook' });
    const pub = checkbox('public', 'Public', 'Anyone with the URL can open it. If not set, the URL carries an access token.');
    const local = checkbox('localhost', 'The service listens on localhost only', 'For servers bound to 127.0.0.1 and not to 0.0.0.0.');
    modal({ title: 'Expose a port', submit: true, body: h('div.form', field('Port', port), field('Title', title), pub, local),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Expose port', kind: 'primary', submit: true, onClick: async () => {
        const p = Number(port.value);
        if (!(Number.isInteger(p) && p >= 1 && p <= 65535)) { port.setAttribute('aria-invalid', 'true'); port.focus(); throw new Error('Enter a port from 1 to 65535.'); }
        const name = title.value.trim();
        const r = await host({ port: p, public: pub.querySelector('input').checked, localhost: local.querySelector('input').checked, title: name || undefined });
        rows = [{ ...r, port: p, title: name }, ...(rows || []).filter((x) => x.port !== p)];
        toast(`Port ${p} is live`);
        load();
      } }] });
  }

  // Re-POST a hosted port with changes (access, firewall, un-hide). Needs a running sandbox.
  const rehost = (r, extra) => host({ port: r.port, public: r.access === 'public', localhost: !!r.localhost, title: r.title || undefined, ...extra });
  const change = (p, msg) => p.then(() => { toast(msg); load(); }, toastErr);
  const rules = (r) => [...(r.firewall?.allow || []).map((c) => `allow ${c}`), ...(r.firewall?.deny || []).map((c) => `deny ${c}`)];

  function draw() {
    const off = why();
    const add = () => btn('Expose a port…', { kind: 'primary', disabled: !!off, title: off || null, onClick: expose, attrs: { 'data-create': '' } });
    patch(list, [rows, off], () => section({
      title: 'Public URLs', count: rows.length || null, actions: rows.length ? add() : null, hint: rows.length && off ? off : null,
      body: table({
        rows,
        emptyEl: empty({ title: 'No public URLs', text: off || 'Expose a port to open a dev server, a preview or an API of this sandbox in any browser that reaches this server.', action: add() }),
        cols: [
          { label: 'Port', render: (r) => [h('span.primary-cell', String(r.port)), r.title ? h('span.sub', r.title) : null] },
          { label: 'URL', name: '', cls: 'wrap', render: (r) => (r.hidden ? h('span.faint', 'Hidden')
            : r.url ? h('div.row', h('a', { href: r.url, target: '_blank', rel: 'noopener', style: { color: 'var(--accent-text)', overflowWrap: 'anywhere' } }, r.url.replace(/([?&]_token=)[^&]+/, '$1…')), copyBtn(r.url, 'Copy URL')) : h('span.faint', r.message || r.error || '—')) },
          { label: 'Who can open it', name: '', render: (r) => (r.hidden ? null : [r.access === 'public' ? 'Anyone with the URL' : 'Needs the token in the URL',
            rules(r).length ? h('span.faint', { title: rules(r).join(', ') }, ` · ${rules(r).length} firewall rule${rules(r).length > 1 ? 's' : ''}`) : null]) },
          { label: h('span.sr-only', 'Actions'), cls: 'act', render: (r) => (listSupported ? menuButton(() => [
            r.hidden ? { label: 'Show again', disabled: !!off, onClick: () => change(rehost(r), `Port ${r.port} is live again`) }
              : { label: r.access === 'public' ? 'Require the access token' : 'Make public', disabled: !!off,
                onClick: () => change(rehost(r, { public: r.access !== 'public' }), r.access === 'public' ? 'The URL now needs its token' : 'Anyone with the URL can open it') },
            { label: 'Firewall…', disabled: !!off, onClick: () => firewall(r) },
            r.pathUrl && r.pathUrl !== r.url ? { label: 'Copy path URL', onClick: () => copy(r.pathUrl).then(() => toast('Copied')) } : null,
            '-',
            !r.hidden ? { label: 'Hide…', danger: true, onClick: async () => {
              if (!(await confirmDialog({ title: `Hide port ${r.port}?`, desc: 'The URL stops working. You can show it again later with the same settings.', confirm: 'Hide', danger: true }))) return;
              change(api.del(`/sandboxes/${id}/host/${r.port}`), `Port ${r.port} hidden`);
            } } : null,
          ], { title: `Actions for port ${r.port}` }) : null) },
        ],
      }),
    }));
  }

  function firewall(r) {
    const area = (list, placeholder) => h('textarea.textarea.mono', { rows: 3, spellcheck: 'false', value: (list || []).join('\n'), placeholder });
    const allow = area(r.firewall?.allow, '192.168.1.0/24\n100.64.0.0/10'), deny = area(r.firewall?.deny, '192.168.1.50/32');
    const lines = (t) => t.value.split(/[\s,]+/).filter(Boolean);
    modal({ title: `Firewall for port ${r.port}`, desc: 'Which addresses may open the URL.',
      body: h('div.form', field('Allow', allow, 'One CIDR per line. With a rule here, every other address is blocked.'), field('Deny', deny, 'One CIDR per line. Deny always wins.')),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', submit: true, onClick: async () => {
        await rehost(r, { firewall: { allow: lines(allow), deny: lines(deny) } }); toast('Firewall saved'); load();
      } }] });
  }

  async function load() {
    try { const r = await api.get(`/sandboxes/${id}/host`, { all: 1 }, { signal: ctx.signal }); rows = r.ports || r.hostedPorts || []; }
    catch (e) {
      if (e.name === 'AbortError') return;
      if (isMissing(e)) { listSupported = false; rows ??= []; }
      else if (!rows) return list.replaceChildren(errorBox(e, load));
      else toastErr(e);
    }
    draw();
  }
  await load();
  ctx.onSandbox(() => rows && draw());
}
