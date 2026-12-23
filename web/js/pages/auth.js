// Sign in and create an account: /login, /signup?invite=CODE. Also the frame of the other pages without a sidebar.
import { h, icon, btn } from '../dom.js';
import { auth, errText } from '../api.js';
import { brand, field } from '../ui.js';

// gate(home, …kids): the logo and one narrow column in the middle of the window. No box.
export const gate = (home, ...kids) => h('div.auth', h('div.auth-card', brand(home), kids));
// A form of such a page: submit(button) runs with the button busy, and what it throws is shown above the button.
export function gateForm(label, submit, ...fields) {
  const err = h('div.notice.err', { role: 'alert', hidden: true });
  const button = btn(label, { kind: 'primary', type: 'submit' });
  const form = h('form.stack', { novalidate: true, style: { gap: '16px' } }, fields, err, button);
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    err.hidden = true;
    const spin = h('span.spinner');
    button.disabled = true; button.prepend(spin);
    try { await submit(); } catch (e2) {
      err.replaceChildren(icon('alert'), h('div', errText(e2))); err.hidden = false;
    } finally { spin.remove(); button.disabled = false; }
  });
  return form;
}

export default async function (ctx) {
  const signup = ctx.path === '/signup';
  const next = ctx.query.get('next') || '/sandboxes', keep = new URLSearchParams(ctx.query);
  if (signup) keep.delete('invite'); // a code for signing up has no use on the other page
  const q = keep.toString();
  const text = (attrs) => h('input.input', { required: true, autocapitalize: 'none', spellcheck: 'false', ...attrs });
  const user = text({ name: 'username', autocomplete: 'username' });
  const pass = text({ name: 'password', type: 'password', autocomplete: signup ? 'new-password' : 'current-password' });
  // An admin's link carries an invite code. Without one, the field appears when the server asks for a code.
  const invite = text({ name: 'invite', autocomplete: 'off', class: 'mono', value: ctx.query.get('invite') || '' });
  const inviteField = h('div', { hidden: !invite.value }, field('Invite code', invite));
  const stop = (el, message) => { el.focus(); throw new Error(message); };

  ctx.title(signup ? 'Create account' : 'Sign in');
  ctx.root.append(gate('/',
    h('h1', { style: { marginBottom: '16px' } }, signup ? 'Create your account' : 'Sign in'),
    gateForm(signup ? 'Create account' : 'Sign in', async () => {
      const username = user.value.trim(), password = pass.value, inviteCode = invite.value.trim() || undefined;
      if (!username || !password) stop(username ? pass : user, 'Enter a username and a password.');
      if (signup && password.length < 8) stop(pass, 'Use at least 8 characters for the password.');
      try {
        const r = await (signup ? auth.signup({ username, password, inviteCode }) : auth.login({ username, password }));
        ctx.session.me = r.user || r;
      } catch (e) {
        if (e.code === 'signup_closed' || e.code === 'invalid_invite') { inviteField.hidden = false; invite.focus(); } else pass.select();
        throw e.status === 401 ? new Error('Wrong username or password.') : e;
      }
      // full navigation: rebuilds the shell with the new session
      location.replace(next.startsWith('/') && !next.startsWith('//') ? next : '/sandboxes');
    }, field('Username', user), field('Password', pass, signup ? 'At least 8 characters.' : null), signup ? inviteField : null),
    h('p.alt', signup ? 'Already have an account? ' : 'New here? ',
      h('a', { href: `${signup ? '/login' : '/signup'}${q ? `?${q}` : ''}` }, signup ? 'Sign in' : 'Create an account'))));
  user.focus();
}
