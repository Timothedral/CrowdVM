// CI runners: GitHub Actions jobs with runs-on: crowdvm, each in a fresh sandbox. What fails or waits first, then the jobs and repositories.
import { h, btn, icon, time, duration, num, plural, every, patch } from '../dom.js';
import { api } from '../api.js';
import { pageHead, section, card, facts, stats, status, table, modal, segmented, empty, loading, errorBox, copyable, toast, toastErr, field, checkbox, menuButton, confirmDialog } from '../ui.js';
import { nameButton } from './environment.js';

const JOB = {
  queued: ['busy', 'queued'], running: ['ok', 'running'], success: ['', 'passed'], failure: ['err', 'failed'],
  failed: ['err', 'error'], refused: ['warn', 'refused'], paused: ['warn', 'paused'], cancelled: ['off', 'cancelled'], skipped: ['off', 'skipped'],
};
const REPO = { failing: ['err', 'failing'], 'public-blocked': ['warn', 'public repositories are off'] }; // the others are fine and say nothing
const jobState = (s, title) => { const [kind, text] = JOB[s] || ['', s || 'unknown']; return status(kind, text, title); };
const isActive = (j) => j.state === 'queued' || j.state === 'running';
const sec = (s) => (s == null || s < 0 ? '—' : duration(s));
const rich = (s = '') => String(s).split('`').map((p, i) => (i % 2 ? h('code', p) : p)); // `code` in server messages
const openTab = (url) => window.open(url, '_blank', 'noopener');
const jobName = (j) => j.jobName || `Job ${j.id}`;
const SNIPPET = 'runs-on: crowdvm';
const BREAK = { minWidth: 0, overflowWrap: 'anywhere' };

export default async function (ctx) {
  ctx.title('CI runners');
  const f = { state: 'all', repo: '' };
  let data = null, seq = 0;
  const repos = new Set();
  const top = h('div'), filters = h('div'), jobsEl = h('div'), rest = h('div'), body = h('div', loading());
  const repoSel = h('select.select', { 'aria-label': 'Repository', onchange: () => { f.repo = repoSel.value; load(); } });
  const jobs = section({ title: 'Jobs', body: [h('div.toolbar', { style: { marginTop: '12px' } }, filters, repoSel), jobsEl] });
  const layout = [top, jobs, rest];
  ctx.root.append(pageHead({ title: 'CI runners', actions: btn('Connect GitHub', { kind: 'primary', onClick: connect, attrs: { 'data-create': '' } }) }), body);

  async function load(quiet) {
    const mine = ++seq;
    try {
      const r = await api.get('/ci', { state: f.state, repo: f.repo, limit: 100 }, { signal: ctx.signal });
      if (mine !== seq) return; // a newer filter is on its way
      data = r;
      render(r);
      if (!top.isConnected) body.replaceChildren(...layout);
    } catch (e) {
      if (e.name === 'AbortError' || quiet || mine !== seq) return;
      if (data) toastErr(e); else body.replaceChildren(errorBox(e, load));
    }
  }

  function render(r) {
    const linked = r.installations.length > 0, st = r.stats;
    jobs.hidden = !linked;
    patch(top, { s: r.setup, st, linked, p: r.pendingLinks }, () => [
      ...(r.pendingLinks || []).map((l) => h('div.notice.warn', { style: { marginBottom: '16px' } }, icon('alert'), h('div.grow', `The GitHub account ${l.accountLogin} was connected from the command line. Its jobs run after you confirm it.`), btn('Confirm…', { size: 'sm', onClick: () => confirmLink(l.id) }))),
      r.setup.complete ? null : setup(r.setup),
      linked ? stats([
        { label: 'Jobs, 7 days', value: num(st.jobs), hint: `${num(st.running)} running now` },
        { label: 'Passed', value: st.successRate == null ? '—' : `${Math.round(st.successRate * 100)}%`, hint: 'of finished jobs' },
        { label: 'Median wait', value: sec(st.medianWaitSeconds), hint: st.medianRunSeconds == null ? 'until the runner starts' : `then ${sec(st.medianRunSeconds)} to run` },
        { label: 'Cost, 7 days', value: num(st.costDollars, 2), hint: 'credits' },
      ]) : null,
      r.setup.problems.length ? section({ title: 'Could not run', count: 'last 7 days', body: table({ rows: r.setup.problems, cols: [
        { label: 'Problem', render: (p) => [nameButton(h('span', rich(p.message)), () => openJob(p.jobId)), h('span.sub', p.repo)] },
        { label: 'Last', render: (p) => h('span.muted', time(p.at)) },
        { label: 'Jobs', cls: 'num', render: (p) => num(p.count || 1) },
      ] }) }) : null,
    ]);
    top.style.marginBottom = linked || !r.setup.complete ? '32px' : '';
    patch(filters, r.counts, (c) => segmented([['all', 'All', c.all], ['active', 'Active', c.active], ['failed', 'Failed', c.failed]], f.state, (v) => { f.state = v; load(); }, 'Job state'));
    for (const i of r.installations) for (const x of i.repositories) repos.add(x.fullName);
    patch(repoSel, [...repos].sort(), (list) => [h('option', { value: '' }, 'All repositories'), ...list.map((n) => h('option', { value: n, selected: n === f.repo }, n))]);
    patch(jobsEl, { j: r.jobs, f }, () => jobsTable(r.jobs));
    patch(rest, { i: r.installations, d: st.perDay, f, linked }, () => h('div.stack.loose', { style: { marginTop: '32px' } },
      r.installations.filter((i) => !f.repo || i.repositories.length).map(account), // the repository filter hides the other accounts
      linked ? card({ title: 'Jobs per day', body: dayChart(st.perDay) }) : null, workflowHelp()));
  }

  // ---------------- sections ----------------
  const setup = (s) => section({ title: 'Set up', count: `${s.steps.filter((x) => x.done).length} of ${s.steps.length} done`,
    hint: 'Each GitHub Actions job runs in a fresh sandbox that is deleted when the job ends. The server asks GitHub for new jobs, so nothing has to reach this network from outside.',
    body: h('ol.stack', { style: { listStyle: 'none', margin: 0, padding: 0, gap: '16px' } }, s.steps.map((st, i) => h('li.row', { style: { alignItems: 'flex-start' }, 'aria-current': st.id === s.next ? 'step' : null },
      h('span.faint.num', { 'aria-hidden': 'true', style: { flex: 'none', width: '20px' } }, st.done ? icon('check') : `${i + 1}.`),
      h('div.stack.tight.grow', h('span', { class: st.done ? 'muted' : '', style: { fontWeight: st.id === s.next ? 600 : 400 } }, st.title, h('span.sr-only', st.done ? ' (done)' : ' (to do)')), stepDetail(st, st.id === s.next))))) });
  function stepDetail(st, next) {
    if (st.done) return null;
    if (st.id === 'install') return h('div.row.wrap', btn('Connect GitHub…', { size: 'sm', onClick: connect }), h('span.small.faint', 'With a GitHub token. CrowdVM has no GitHub App.'));
    if (st.id === 'workflow') return h('span.small.muted', 'See “Use it in a workflow” below.');
    return next ? h('span.small.muted', rich(st.detail)) : null;
  }

  function jobsTable(list) {
    const what = { all: 'No jobs yet', active: 'No active jobs', failed: 'No failed jobs' }[f.state];
    return table({
      rows: list, onRow: (j) => openJob(j), rowLabel: (j) => `${jobName(j)} in ${j.repo}: ${JOB[j.state]?.[1] || j.state}`,
      emptyEl: empty({ title: what, text: f.repo ? `Nothing in ${f.repo} in this view.` : f.state === 'all' ? `A job appears here when a workflow uses ${SNIPPET}.` : null }),
      cols: [
        { label: 'Job', render: (j) => [nameButton(jobName(j), () => openJob(j)), h('span.sub', j.repo, j.workflowName ? ` · ${j.workflowName}` : '')] },
        { label: 'State', render: (j) => jobState(j.state, j.error) },
        { label: 'Branch', cls: 'wrap', render: (j) => (j.headBranch ? h('span.tag', j.headBranch) : null) },
        { label: 'Queued', render: (j) => h('span.muted', time(j.queuedAt)) },
        { label: 'Took', cls: 'num', render: (j) => (j.runSeconds != null ? duration(j.runSeconds) : j.state === 'running' && j.runStartedAt ? h('span.muted', duration((Date.now() - Date.parse(j.runStartedAt)) / 1000)) : null) },
        { label: '', cls: 'act', render: (j) => menuButton([
          { label: 'Log…', onClick: () => openJob(j) },
          j.sandboxId && j.sandboxState !== 'deleted' ? { label: 'Open sandbox', href: `/sandboxes/${j.sandboxId}` } : null,
          j.htmlUrl ? { label: 'Open on GitHub ↗', onClick: () => openTab(j.htmlUrl) } : null,
        ], { title: `Actions for ${jobName(j)}` }) },
      ],
    });
  }

  function account(a) {
    const pub = !a.allowPublicRepos ? 'public repositories off' : a.publicRepoUsers.length ? `public repositories: ${plural(a.publicRepoUsers.length, 'allowed user')}` : 'public repositories: anyone';
    return section({
      title: a.accountLogin, count: `${a.accountType === 'Organization' ? 'GitHub organization' : 'GitHub account'}, ${pub}`,
      actions: menuButton([
        { label: 'Public repositories…', onClick: () => publicDialog(a) }, { label: 'Open on GitHub ↗', onClick: () => openTab(a.manageUrl) },
        '-', { label: 'Unlink…', danger: true, onClick: () => unlink(a) }], { title: `Actions for ${a.accountLogin}` }),
      body: table({
        rows: a.repositories, emptyEl: h('p.faint', 'This token sees no repositories yet. The server asks GitHub every 15 seconds.'),
        cols: [
          { label: 'Repository', render: (x) => [h('a.primary-cell', { href: x.htmlUrl, target: '_blank', rel: 'noopener' }, x.fullName), h('span.sub', x.private ? 'private' : 'public')] },
          { label: 'Status', name: '', cls: 'wrap', render: (x) => (REPO[x.status] ? status(REPO[x.status][0], REPO[x.status][1], x.lastError) : null) },
          { label: 'Last job', render: (x) => (x.lastAt ? h('span.row', jobState(x.lastState), h('span.muted', time(x.lastAt))) : h('span.faint', 'none yet')) },
          { label: 'Jobs, 7 days', cls: 'num', render: (x) => num(x.jobs7d) },
        ],
      }),
    });
  }

  // Passed, failed and other jobs per UTC day, stacked.
  function dayChart(days) {
    const parts = [['success', 'passed', 'var(--accent)'], ['failure', 'failed', 'var(--err)'], ['other', 'other', 'var(--text-3)']];
    const max = Math.max(1, ...days.map((d) => d.success + d.failure + d.other));
    const fmt = (d, o) => new Date(`${d}T00:00:00Z`).toLocaleDateString(undefined, { timeZone: 'UTC', ...o });
    return h('div.stack',
      h('ul', { 'aria-label': 'Jobs per day', style: { display: 'grid', gridTemplateColumns: 'repeat(7, minmax(0, 1fr))', gap: '8px', height: '140px', margin: 0, padding: 0, listStyle: 'none' } },
        days.map((d) => {
          const total = d.success + d.failure + d.other;
          const label = `${fmt(d.day, { weekday: 'long', month: 'short', day: 'numeric' })}: ${total ? parts.map(([k, l]) => `${d[k]} ${l}`).join(', ') : 'no jobs'}`;
          return h('li', { title: label, style: { display: 'flex', flexDirection: 'column', alignItems: 'center', gap: '4px', minWidth: 0 } },
            h('span.sr-only', label),
            h('span.small.muted.num', { 'aria-hidden': 'true' }, total || ''),
            h('div', { 'aria-hidden': 'true', style: { flex: 1, width: '100%', maxWidth: '40px', display: 'flex', flexDirection: 'column-reverse', gap: '1px' } },
              parts.map(([k, , c]) => (d[k] ? h('div', { style: { height: `${(d[k] / max) * 100}%`, background: c, borderRadius: '2px' } }) : null))),
            h('span.small.faint', { 'aria-hidden': 'true' }, fmt(d.day, { weekday: 'short' })));
        })),
      h('div.legend', { 'aria-hidden': 'true' }, parts.map(([, l, c]) => h('span', h('span.sw', { style: { background: c } }), l))));
  }

  const workflowHelp = () => section({ title: 'Use it in a workflow', body: h('div.stack',
    h('div', { style: { maxWidth: '320px' } }, copyable(SNIPPET, { label: 'Copy runs-on line' })),
    facts([
      ['Other sizes', h('span.tags', ['small', 'large', 'xlarge'].map((s) => h('code', `crowdvm-${s}`)))],
      ['Keep a failed job', h('span', h('code', 'crowdvm/debug'), ' keeps the sandbox for 30 minutes when the job fails.')],
      ['Start from a snapshot', h('span', h('code', 'crowdvm/from=<snapshot>'), ' starts from a saved snapshot. It works with every size.')],
    ])) });

  // ---------------- dialogs ----------------
  function connect() {
    const token = h('input.input.mono', { type: 'password', autocomplete: 'off', spellcheck: 'false', placeholder: 'github_pat_… or ghp_…' });
    const accountIn = h('input.input', { autocomplete: 'off', spellcheck: 'false', placeholder: 'The token’s own user' });
    const apiUrl = h('input.input.mono', { type: 'url', placeholder: 'https://api.github.com' });
    const wallet = ctx.session.view; // the connect bills the viewed organization (X-CrowdVM-Org)
    modal({
      title: 'Connect GitHub', submit: true,
      desc: 'The server asks GitHub for queued jobs with this token. It is stored encrypted and never shown again.',
      body: h('div.stack', { style: { gap: '16px' } },
        field('GitHub token', token, ['Fine-grained: Actions read, Administration read/write and Metadata read on the repositories. Classic: ', h('code', 'repo'), ', plus ', h('code', 'admin:org'), ' for organizations.']),
        field('Account or organization', accountIn, 'Whose repositories run on CrowdVM. A personal account needs its own token.'),
        h('details.more', h('summary', icon('chevron', 'sm'), 'GitHub Enterprise Server'), h('div.stack', field('API URL', apiUrl, 'For example https://github.example.com/api/v3'))),
        wallet ? h('p.muted', 'Jobs bill to ', h('b', wallet.name), '.') : null),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Connect', kind: 'primary', submit: true, onClick: async () => {
        let r = await api.post('/ci/connect', { token: token.value.trim(), account: accountIn.value.trim() || undefined, apiUrl: apiUrl.value.trim() || undefined, confirm: true });
        if (r.link.confirmRequired) r = await api.post('/ci/connect', { linkId: r.link.id, confirm: true });
        toast(`Linked ${r.link.accountLogin}. Its repositories show up within 15 seconds.`);
        load();
      } }],
    });
  }

  function confirmLink(id) {
    history.replaceState(null, '', '/ci');
    modal({
      title: 'Link GitHub account?',
      desc: 'A GitHub account was connected with a token from the command line. Confirm to run its CI jobs in sandboxes billed to you.',
      body: h('p.muted', 'Pending link ', h('code', { style: BREAK }, id)),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Link account', kind: 'primary', submit: true, onClick: async () => {
        const r = await api.post('/ci/connect', { linkId: id, confirm: true });
        toast(`Linked ${r.link.accountLogin}`);
        load();
      } }],
    });
  }

  function publicDialog(a) {
    const allow = checkbox('allow', 'Run jobs from public repositories', 'Anyone who can open a pull request could otherwise run code on your nodes. Limit it to the users below.', a.allowPublicRepos);
    const users = h('textarea.textarea.mono', { rows: 3, spellcheck: 'false', placeholder: 'octocat, hubot', value: a.publicRepoUsers.join(', ') });
    modal({
      title: `Public repositories of ${a.accountLogin}`, submit: true,
      body: h('div.stack', { style: { gap: '16px' } }, allow, field('Allowed GitHub users', users, 'Both the author of a run and whoever started it must be listed. Leave empty to allow anyone.')),
      actions: [{ label: 'Cancel', onClick: () => true }, { label: 'Save', kind: 'primary', submit: true, onClick: async () => {
        await api.post('/ci/public', { account: a.id, allow: allow.querySelector('input').checked, users: users.value });
        toast('Public repository settings saved');
        load();
      } }],
    });
  }

  async function unlink(a) {
    if (!(await confirmDialog({ title: `Unlink ${a.accountLogin}?`, desc: 'CrowdVM stops picking up jobs from its repositories and deletes the stored token.', confirm: 'Unlink', danger: true }))) return;
    try { await api.del(`/ci/links/${a.id}`); toast(`${a.accountLogin} unlinked`); load(); } catch (e) { toastErr(e); }
  }

  // Job details and log. Accepts a job or a job id; refreshes itself while the job is active.
  function openJob(jobOrId) {
    let j = typeof jobOrId === 'object' ? jobOrId : null;
    const id = j ? j.id : jobOrId;
    const info = h('div', loading()), logBox = h('div');
    const stop = new AbortController();
    ctx.signal.addEventListener('abort', () => stop.abort());
    const m = modal({
      title: j ? jobName(j) : `Job ${id}`, desc: j ? j.repo : null, wide: true,
      body: h('div.stack', info, logBox),
      actions: [{ label: 'Refresh', onClick: async () => { await refresh(); return false; } }, { label: 'Close', kind: 'primary', onClick: () => true }],
      onClose: () => stop.abort(),
    });
    const pre = h('pre.console', { tabindex: '0', 'aria-label': 'Job log', style: { maxHeight: '50vh', margin: 0 } });
    async function refresh() {
      try {
        j = (await api.get(`/ci/jobs/${id}`, undefined, { signal: stop.signal })).job;
        m.dlg.querySelector('#dlg-t').textContent = jobName(j);
        patch(info, j, () => details(j, m.close));
        const { log } = await api.get(`/ci/jobs/${id}/logs`, undefined, { signal: stop.signal });
        const atEnd = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 24;
        pre.textContent = log || (j.state === 'queued' ? 'The job has not started yet.' : 'No log yet.');
        if (!pre.isConnected) logBox.replaceChildren(pre);
        if (atEnd) pre.scrollTop = pre.scrollHeight;
      } catch (e) { if (e.name !== 'AbortError') (j ? logBox : info).replaceChildren(errorBox(e, refresh)); }
    }
    refresh();
    every(5000, () => j && isActive(j) && refresh(), stop.signal);
  }

  const details = (j, close) => h('div.stack',
    j.error ? h('div.notice.err', icon('alert'), h('div', { style: BREAK }, rich(j.error))) : null,
    facts([
      ['State', jobState(j.state)],
      ['Repository', [j.repo, j.workflowName ? h('span.faint', j.workflowName) : null]],
      ['Commit', j.headBranch ? [h('span.tag', j.headBranch), j.headSha ? h('code.faint', j.headSha.slice(0, 7)) : null] : null],
      ['Runner', [h('code', j.label), h('span.faint', `${j.machineClass} size`)]],
      ['Sandbox', !j.sandboxId ? h('span.faint', 'none') : j.sandboxState === 'deleted' ? h('span.faint', `${j.sandboxId}, deleted`)
        : [h('a', { href: `/sandboxes/${j.sandboxId}`, onclick: () => close() }, j.sandboxId), j.sandboxState === 'kept' ? h('span.faint', 'kept for debugging') : null]],
      ['Timing', h('span', 'queued ', time(j.queuedAt), `, waited ${sec(j.waitSeconds)}, `, j.runSeconds != null ? `ran ${sec(j.runSeconds)}` : j.state === 'running' ? 'still running' : 'did not run')],
      ['Cost', j.costDollars != null ? `${num(j.costDollars, 3)} credits` : null],
      ['On GitHub', j.htmlUrl ? h('a', { href: j.htmlUrl, target: '_blank', rel: 'noopener' }, 'Open the run ↗') : null],
    ]));

  await load();
  const pending = ctx.query.get('confirm');
  if (pending) confirmLink(pending);
  every(5000, () => data && (data.counts.active > 0 || (!f.repo && data.installations.some((i) => !i.repositories.length))) && load(true), ctx.signal);
}
