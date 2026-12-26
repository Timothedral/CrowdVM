# Dashboard design

How every page of the web dashboard (`web/`) is built. Pattern pages to copy from:
`web/js/pages/sandboxes.js` (list), `sandbox.js` and `nodes.js` (detail). Contract with the server: `web/README.md`.

## Principles

1. **A page answers a question at a glance.** What runs, what is broken or waits, how much room is left, what needs me. Put that first. Everything else goes to a detail page.
2. **Hierarchy comes from type, weight, spacing and alignment.** Not from borders and fills. No box around a list, a fact or a form. One box level at most, and only for a tool with its own inside (terminal, file browser, chart).
3. **Healthy is quiet.** Colour means "look here": amber for a warning, red for broken. The accent marks the primary button and a live thing. A healthy row shows no status word at all (a node), or a dot and a word when the state is the point (a sandbox).
4. **Problems first.** Lists sort rows that need attention to the top and say why in words, in the row.
5. **The name is never hidden.** It is the first column, it wraps, and nothing is drawn over it.
6. **Short, plain English** for readers whose first language is not English. Sentence case. One idea per sentence. No paragraph under a title: say it where the choice is made (field hint, dialog text, empty state).

## Tokens (`web/css/app.css`)

Use tokens only: never a hex colour, a new font size or a shadow in a page. Each token has a light and a dark value.

| Kind | Tokens |
|---|---|
| Surfaces | `--bg` page, `--bg-sidebar`, `--surface` inputs, menus, dialogs, `--surface-2` hover and code, `--surface-3` selected and tracks |
| Lines | `--border` hairline, `--border-strong` control outline |
| Text | `--text`, `--text-2` secondary (`.muted`), `--text-3` labels and hints (`.faint`). All pass AA on `--bg`; on `--surface-3` use `--text-2`. |
| Meaning | `--accent` (+`-hover`, `-fg`, `-soft`, `-text`), `--warn` and `--err` (+`-soft`, `-text`). `--ok*` is the accent. There is no other colour. |
| Type | 14/20 body, 12/18 `.small`, 18/28 `h1`, 14 semibold `h2`, 20 semibold stat value, 12.5 mono (`code`, `.mono`). Weights 400, 500, 600. |
| Space | 4 px steps: 4, 8, 12, 16, 24, 32. Between sections 32. Radius 6 (`--radius-sm`) for controls, 8 for boxes. |
| Width | Content is at most 1280 px. Classes `hide-lg` ≤1360, `hide-md` ≤1100, `hide-sm` ≤860 (the sidebar becomes a drawer), `hide-xs` ≤640. |

Helper classes: `.row` (+`.wrap`, `.between`, `.end`), `.stack` (+`.tight` 4, `.loose` 32), `.grow`, `.grid.side` (main + 320 px column), `.muted`, `.faint`, `.small`, `.num`, `.truncate`, `.nowrap`, `.form` (fields in one column, at most 560 px), `.fields` (two columns), `.toolbar`, `.tags` + `.tag` (labels as `key=value`), `.sr-only`.

## Components

`dom.js`: `h('tag.class', {attrs}, …children)` builds every element. Children are text or nodes, **never HTML strings**, so data is always escaped. Also `btn`, `icon`, `time`, `ago`, `dateTime`, `duration`, `bytes`, `mib`, `num`, `plural`, `copy`, `every(ms, fn, ctx.signal)` (polling) and `patch(el, data, render)` (redraw only when `data` changed, so focus and scroll survive polling).

| Function (`ui.js`) | Use |
|---|---|
| `pageHead({title, crumbs, meta, actions})` | Top of every page. `crumbs: [{label, href}]` on a detail page. `meta`: one quiet line of facts. `actions`: at most one primary button, then plain ones, then `menuButton`. No text under the title. |
| `section({title, count, actions, hint, body})` | A titled part of a page with a hairline under the title. `count` is quiet text after the title, `hint` one sentence. |
| `facts([[label, value], …])` | Label and value pairs. A pair with a `null` value is left out. |
| `stats([{label, value, of, pct, warn, hint}])` | The 2 to 5 numbers that sum up a page or section. `pct` adds a bar, `warn` as in `usage`. |
| `table({cols, rows, onRow, rowLabel, emptyEl})` | Every list. `cols: [{label, name, cls, render(row)}]`. First column: the name as `a.primary-cell`, with `span.sub` lines under it. Too narrow for the columns, a row turns into its name plus "label value" pairs by itself. `cls`: `num` (right, digits aligned), `act` (row menu, last), `wrap`, `hide-*`. `name: ''` hides the label in the narrow form. |
| `searchBox(label, onInput)`, `segmented(options, value, onChange, label)` | List filters. `options: [[value, label, count?]]`. Also for a choice of 2 to 5 in a form. |
| `status(kind, text, title)` | A dot and a word. `kind`: `''` neutral, `ok` live, `busy`, `warn`, `err`, `off`. `stateChip(state)` does it for API state names. |
| `usage(used, total, unit, label, warn)` | "12 / 24 GiB" over a thin bar. With `warn` it turns amber from 90 %: only for what must not run full (disk). Fully booked vCPU and memory are good use, not a problem. |
| `btn(label, {kind, size, onClick, title, disabled})` | `kind`: `''`, `primary`, `ghost`, `danger`, `danger solid`. A button has a label **or** an icon (`btn('', {ico, title})`), never both. A label that opens a dialog ends in `…`. |
| `menuButton(items, {label, title})`, `openMenu(anchor, items)` | `items: [{label, onClick, href, danger, disabled, title, checked} \| '-' \| {header}]`. Text only. Destructive item last, after `'-'`. |
| `nameButton(label, onClick)` | The name in a table's first column when it opens a dialog instead of a page. |
| `modal({title, desc, body, actions, wide, keep, submit})` | `actions: [{label, kind, submit, onClick}]`. `onClick` may be async; throw an `Error` to show it in the dialog; return `false` to keep it open. A click beside it closes it only while nothing was typed; `keep: true` never. |
| `confirmDialog({title, desc, confirm, danger, typeToConfirm})` | Resolves `true` or `false`. Every destructive action asks. `secretDialog` shows a secret once. |
| `field(label, control, hint)`, `checkbox(name, title, desc)` | Form rows. Controls: `h('input.input')`, `h('select.select')`, `h('textarea.textarea')`, plus `.mono` for code. |
| `toast(text)`, `toastErr(e)` | Result of an action. `notice`: `h('div.notice.warn', icon('alert'), h('div', …))` for a state of the page (`.warn`, `.err`, or none). |
| `empty({title, text, action})`, `loading(text)`, `errorBox(e, retry)` | See patterns. |
| `copyable(text)`, `copyBtn(text)`, `idText(id)` | A command or id to copy. |
| `tabs([[key, label]], current, base)` | Sub-pages of one thing, as links. |
| `card({title, sub, actions, body, flush})` | The one box. Only for a terminal, a file browser, a chart or a feed. |

`sbx.js` holds what is shared about sandboxes: dialogs (`createSandboxDialog`, `resumeDialog`, `forkDialog`, …), `sandboxMenu`, `problem(sb)`, `sizeText`, `nodeOf`.

## Page patterns

A page module exports `default async function (ctx)` and appends to `ctx.root`. `ctx` has `params`, `query`, `nav(path)`, `session`, `signal` (aborts when the user leaves), `title(text)`, `setNavCount(href, n)`.

**List** (`sandboxes.js`): `pageHead` with the create button (`'data-create': ''`, key `c`) → optional `stats` → `h('div.toolbar', searchBox, segmented with counts, select)` → `table`. Sort problems first. Poll with `every` and draw with `patch`. Row click and the name link open the detail page. Row actions sit in one `menuButton` in an `act` column, or only on the detail page.

**Detail** (`sandbox.js`, `nodes.js`): `pageHead` with `crumbs`, the name as title (a `stateChip` after it when state matters), `meta`, actions → notices for what is wrong, each with what to do → `tabs` if it has sub-pages → `section`s: numbers (`stats`), related rows (`table`), then `facts`. A side column (`div.grid.side`) only for small live lists.

**Settings form** (the pages under Settings): `pageHead` → one `section` per subject, each with `h('form.form', field…, h('div.row', btn('Save', {kind: 'primary', type: 'submit'})))`. Save sits under its fields, left. A list of things inside a section is a `table` with an "Add…" button in the section `actions`. Dangerous actions are the last section, with a `danger` button and a `confirmDialog`.

**Empty**: `empty({title: 'No keys yet', text: one sentence that says what the thing is and how to get one, action: the create button})` in place of the table. No toolbar and no stats without data. A filter without matches: `empty({title: 'No matches', text})`.

**Loading**: draw head and toolbar at once and put `loading()` where the data will appear. Never a blank page, never a spinner over data that is already shown.

**Error**: a failed first load replaces `loading()` with `errorBox(e, load)`. A failed refresh keeps the old data. A failed action: `toastErr(e)`, or throw inside `modal`. Optional endpoints: `isMissing(e)` → hide the feature or say in one line who can turn it on.

## Navigation (`main.js`)

The sidebar shows the daily pages (`MAIN`: Sandboxes, Statistics, Snapshots, Nodes, Environments, Credits). All others are in `SETTINGS` and replace the sidebar while one of them is open. Keys: `g` then the letter in those lists, `c` create, `/` filter, `?` help. A new page needs a line in `ROUTES` and, if it is a top page, in one of the two lists. Every old URL must keep working.

## Do not

- Do not put a box in a box, a border around a fact, or a fill behind a label. No `.card` for lists, forms or facts.
- Do not show a status that says "all good" on every row (`online`, `active`, `ok`). Leave it out.
- Do not use colour to decorate (the one exception is Statistics, `stats.js`: a card and a big number for each of its three charts, and a colour for each machine): no coloured icons, tier or level colours, gradients, glows, shadows on page content, or emoji.
- Do not write uppercase labels, a paragraph under a title, or marketing words. No "Welcome", "powerful", "simply".
- Do not add CSS classes, colours, font sizes, icons-with-labels or a second way to do something a component above does. For a one-off layout use `style: {…}` with the spacing steps. If a component is missing, say so in your report.
- Do not edit `app.css`, `dom.js`, `ui.js`, `icons.js`, `main.js` or `sbx.js` from a page task; do not add a dependency, a build step or a network font.
- Do not build HTML from strings. Do not change `api.js`: it holds the CSRF header, the 401 redirect and the error envelope. Do not touch the token handling in `vnc.js` and `pages/desktop.js`.
- Do not let anything scroll sideways or overlap at 400, 700, 1024, 1440 and 1920 px, with 40-character names and all states at once, in light and dark.
- Do not lose a feature. If you move one, write down where it went.
- Do not ship a control that is not a real `button`, `a`, `input` or `select`, or one without a visible focus ring and a label (`title` or `aria-label` on icon buttons).
