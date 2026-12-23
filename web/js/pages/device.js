// Approve a CLI sign-in: /device?code=XXXX-XXXX
import { h } from '../dom.js';
import { auth } from '../api.js';
import { field } from '../ui.js';
import { gate, gateForm } from './auth.js';

export default async function (ctx) {
  ctx.title('Approve sign-in');
  const me = ctx.session.me || {}, code = (ctx.query.get('code') || '').toUpperCase();
  const input = h('input.input.device-code', { value: code, autocomplete: 'off', autocapitalize: 'characters', spellcheck: 'false', placeholder: 'ABCD-EFGH', style: { height: 'auto' } });
  const page = h('div',
    h('h1', 'Sign in the CLI?'),
    h('p.sub', 'It gets an API key that acts as ', h('b', me.login || me.username || 'you'), '. Approve only if you just ran ', h('code', 'crowdvm login'), '.'),
    gateForm('Approve', async () => {
      const c = input.value.trim().toUpperCase();
      if (!c) { input.focus(); throw new Error('Enter the code from your terminal.'); }
      try { await auth.approveDevice(c); } catch (e) {
        throw e.status === 404 ? new Error('This code is wrong or expired. Run crowdvm login again.') : e;
      }
      ctx.title('Approved');
      page.replaceChildren(h('h1', 'The CLI is signed in'), h('p.sub', { role: 'status' }, 'Go back to your terminal. You can close this tab.'),
        h('p.alt', h('a', { href: '/sandboxes' }, 'Open the dashboard')));
    }, field('Code in your terminal', input)),
    h('p.alt', h('a', { href: '/sandboxes' }, 'Cancel')));
  ctx.root.append(gate('/sandboxes', page));
  (code ? page.querySelector('.btn.primary') : input).focus();
}
