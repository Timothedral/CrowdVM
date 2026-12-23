// What the tool tabs (console, files, agent, desktop) share: they fill the window and need a running sandbox.
import { isLive, isBusy } from '../ui.js';
import { sbAccess } from '../sbx.js';

// Make el as high as the window below it, so its inside scrolls and not the page. side is a list next to it:
// it gets the same limit, or moves below el when the page is narrow (its title then stays in view).
// limit: el keeps its own height and only gets a maximum. below: room to keep free under el.
export function fill(el, ctx, { side, below = 0, limit = false, min = 340 } = {}) {
  ctx.root.style.paddingBottom = '16px';
  const size = () => {
    if (!el.isConnected) return;
    const stacked = side && matchMedia('(max-width: 1100px)').matches;
    const room = Math.max(min, innerHeight - el.getBoundingClientRect().top - scrollY - 16 - (stacked ? 56 : below));
    el.style[limit ? 'maxHeight' : 'height'] = `${room}px`;
    if (side) side.style.maxHeight = stacked ? '' : `${room}px`;
  };
  // What stands above can change its height: the notices of the app and the head of the sandbox.
  const ro = new ResizeObserver(size);
  for (const x of [document.querySelector('.shell-notices'), ctx.root.firstElementChild]) if (x) ro.observe(x);
  addEventListener('resize', size, { signal: ctx.signal });
  ctx.signal.addEventListener('abort', () => ro.disconnect());
  size();
}
// The style of such a side list. The padding leaves room for the hover fill of its rows.
export const sideStyle = { overflow: 'auto', margin: '0 -8px', padding: '0 8px' };

// Why the sandbox cannot be used now, or '' when it can.
export function blocked(sb, todo) {
  if (sbAccess(sb) === 'view') return 'Private to its creator.';
  return isLive(sb.state) ? '' : isBusy(sb.state) ? `Wait until the sandbox runs to ${todo}.` : `Resume the sandbox to ${todo}.`;
}
// Run fn once, when the sandbox can be used.
export function whenUsable(ctx, fn) {
  let done = false;
  ctx.onSandbox((sb) => { if (!done && !blocked(sb, '')) { done = true; fn(); } });
}
