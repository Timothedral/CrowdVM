// Desktop tab: the sandbox's Linux desktop over noVNC.
import { h } from '../dom.js';
import { empty } from '../ui.js';
import { desktopViewer } from '../vnc.js';
import { fill, blocked, whenUsable } from './tool.js';

export default async function open(ctx, root) {
  const why = blocked(ctx.sb, 'open its desktop');
  if (why) {
    root.replaceChildren(empty({ title: 'No desktop now', text: why }));
    return whenUsable(ctx, () => open(ctx, root));
  }
  const v = desktopViewer({ id: ctx.id, signal: ctx.signal, title: ctx.sb.name });
  root.replaceChildren(v.el, h('p.small.faint', { style: { marginTop: '8px' } },
    'Click the screen to type into it. Agents use this same screen. From a terminal: ', h('code', `crowdvm desktop ${ctx.id}`)));
  // As wide as the page, but never higher than the window: the whole screen stays in view.
  fill(v.el.querySelector('.desktop-frame'), ctx, { limit: true, below: 28, min: 200 });
  v.connect();
}
