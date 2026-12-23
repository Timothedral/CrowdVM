// Accept an organization invite link: /invite?code=cvi_…
import { h } from '../dom.js';
import { api } from '../api.js';
import { gate, gateForm } from './auth.js';

export default async function (ctx) {
  ctx.title('Join organization');
  const me = ctx.session.me || {}, code = ctx.query.get('code') || '';
  const page = h('div');
  ctx.root.append(gate('/sandboxes', page));
  if (!code) {
    page.append(h('h1', 'This link has no invite code'), h('p.sub', 'Ask the person who invited you for a new link.'), h('p.alt', h('a', { href: '/sandboxes' }, 'Open the dashboard')));
    return;
  }
  page.append(h('h1', 'Join the organization?'),
    h('p.sub', 'You join as ', h('b', me.login || me.username || 'you'), ' and share sandboxes and credits with its members. Your personal sandboxes and snapshots stay yours.'),
    gateForm('Join', async () => {
      let r;
      try { r = await api.post('/org-invites/accept', { code }); } catch (e) {
        throw e.status === 404 ? new Error('This invite is wrong, used, revoked or expired. Ask for a new link.') : e;
      }
      await ctx.refreshShell?.();
      page.replaceChildren(h('h1', `You joined ${r.org?.name || 'the organization'}`),
        h('p.sub', { role: 'status' }, 'Pick it at the top of the sidebar to see its sandboxes. The ones you create there use its credits.'),
        h('a.btn.primary', { href: '/org' }, 'Open organization'));
    }),
    h('p.alt', h('a', { href: '/sandboxes' }, 'Not now')));
  page.querySelector('.btn.primary').focus();
}
