// Onboarding (design 8.2a): the plan review for a whole starter job, the job
// progress view, the Jobs page and the printable starter sheet. Jobs keep
// polling while they run, whatever page is open. Text only through textContent.
import { $, h, icon, clear, call, errText, state, nav, toast, badge, spinner, plural, shortDate, copyText, debounce, rdnName, emptyState } from './core.js';
import { ago } from './cloud.js';

const SYSTEM_TONE = { 'Active Directory': 'ok', Exchange: 'warn', 'Directory sync': 'info', 'Microsoft 365': 'special', 'ZTG Directory': 'dim' };
const STATE_TONE = { running: 'info', done: 'ok', failed: 'crit', waiting: 'warn', pending: 'dim', skipped: 'dim' };
const STATE_TEXT = { running: 'Running', done: 'Done', failed: 'Failed', waiting: 'Waiting', pending: 'Pending', skipped: 'Skipped' };

/** stepper shows where the technician is: Details, Review, Run. */
export function stepper(at) {
  return h('ol', { class: 'stepper', 'aria-label': 'Onboarding steps' }, ['Details and checks', 'Review the plan', 'Run'].map((t, i) =>
    h('li', { class: i < at ? 'past' : i === at ? 'now' : '' }, h('span', { class: 'stepper-n', text: String(i + 1) }), h('span', { text: t }))));
}

/** cloudHint says when the cloud part is skipped and how to switch it on. */
export function cloudHint() {
  const cs = state.cloud;
  if (cs && cs.configured && cs.onboarding) return null;
  const why = !cs || !cs.configured ? 'Microsoft 365 is not set up for this console' : 'Microsoft 365 onboarding is switched off';
  return h('p', { class: 'note info small', id: 'ob-cloud-hint' }, icon('info'), h('span', {
    text: `${why}, so the account is created in Active Directory and the cloud steps (licenses, cloud groups, usage location) are skipped. Switch onboarding on in the setup, in the Microsoft 365 section.` }));
}

// ---- Checks panel ----------------------------------------------------------------------

const CHECK_ICON = { ok: 'check', warn: 'alert', block: 'ban' };

export function drawChecks(box, report, busy) {
  clear(box).append(h('div', { class: 'card-head' }, h('h3', { text: 'Checks' }),
    h('span', { class: 'count', text: busy ? 'checking' : 'hybrid-ready, before anything is written' })));
  if (!report) {
    box.append(h('p', { class: 'muted small', text: 'Fill in the required fields to run the checks.' }));
    return;
  }
  const checks = report.checks || [];
  const blocks = checks.filter((c) => c.status === 'block').length;
  box.append(h('p', { class: 'check-sum ' + (blocks ? 'crit' : report.warnings ? 'warn' : 'ok'), id: 'ob-check-sum',
    text: blocks ? `Blocked: ${plural(blocks, 'check')} must be fixed before this starter can be onboarded.`
      : report.warnings ? `${plural(report.warnings, 'warning')}; onboarding can go ahead.` : 'Every check passes.' }));
  box.append(h('ul', { class: 'ob-checks', id: 'ob-checks' }, checks.map((c) => h('li', { class: 'ob-check ' + c.status, dataset: { id: c.id, status: c.status } },
    icon(CHECK_ICON[c.status] || 'info'), h('div', null, h('div', { class: 'ob-check-label', text: c.label }), h('div', { class: 'muted small', text: c.message }))))));
}

// ---- Plan review --------------------------------------------------------------------------

let review = null; // { template, form, plan, ticket, seq }

/** showReview builds the onboarding plan for the filled form and shows it in the New object page. */
export async function showReview(template, form, back) {
  review = { template, form, plan: null, ticket: review && review.template === template ? review.ticket : '', seq: 0, back };
  await buildReview();
}

const rebuild = debounce(() => buildReview(), 450);

async function buildReview() {
  const page = $('#page-new');
  const mine = ++review.seq;
  if (!review.plan) {
    clear(page).append(head('Review onboarding', null), h('div', { class: 'loading-line' }, spinner(), ' Building the whole job: checks, AD changes and every cloud step'));
  } else page.classList.add('busy');
  try {
    const p = await call('OnboardingPlan', review.template, review.form, review.ticket);
    if (mine !== review.seq) return;
    review.plan = p;
    drawReview();
  } catch (e) {
    if (mine !== review.seq) return;
    clear(page).append(head('Review onboarding', null), h('p', { class: 'error', role: 'alert', text: errText(e) }),
      h('div', { class: 'actions-row left' }, h('button', { type: 'button', class: 'ghost', onclick: review.back }, icon('back'), 'Back to the form')));
  } finally { page.classList.remove('busy'); }
}

function head(title, sub) {
  return h('div', { class: 'page-head' }, h('div', null, h('h2', { text: title }), sub ? h('p', { class: 'muted', text: sub }) : null), stepper(title.startsWith('Review') ? 1 : 2));
}

function drawReview() {
  const p = review.plan;
  const page = $('#page-new');
  const keepTicket = document.activeElement && document.activeElement.id === 'ob-ticket';
  clear(page).append(head('Review onboarding', `${p.title}. Template ${p.template}, version ${p.templateVersion}. Nothing is written until you start.`));
  const blocks = [...(p.checks.checks || []).filter((c) => c.status === 'block').map((c) => `${c.label}: ${c.message}`),
    ...(p.ad.warnings || []).filter((w) => w.blocking).map((w) => w.message)];
  if (p.tier0) blocks.push('The new account would be Tier 0 (for example through a privileged group). Tier 0 objects are outside every workflow (design principle 4): create it as a privileged change instead.');
  if (p.blocked) {
    page.append(h('div', { class: 'note crit', id: 'ob-blocked', role: 'alert' }, icon('ban'), h('div', null, h('strong', { text: 'This onboarding cannot start.' }),
      h('ul', null, (blocks.length ? blocks : ['A check or an AD warning blocks the plan.']).map((b) => h('li', { text: b }))))));
  }
  const hint = cloudHint();
  if (hint) page.append(hint);

  const ticket = h('input', { id: 'ob-ticket', value: review.ticket, placeholder: 'For example T-1042', spellcheck: 'false', autocomplete: 'off' });
  ticket.addEventListener('input', () => { review.ticket = ticket.value.trim(); $('#ob-start').disabled = true; rebuild(); });
  const meta = h('div', { class: 'plan-meta ob-meta' },
    fact('Runs as', p.technician), fact('Domain controller', p.dc), fact('Microsoft 365 as', p.cloudAccount || 'not signed in'), fact('Steps', String((p.steps || []).filter((s) => !s.skip).length) + ' of ' + (p.steps || []).length));

  const steps = h('ol', { class: 'ob-steps', id: 'ob-steps' }, (p.steps || []).map((s, i) => h('li', { class: 'ob-step' + (s.skip ? ' skip' : ''), dataset: { id: s.id } },
    h('span', { class: 'ob-n', text: String(i + 1) }),
    h('div', { class: 'ob-step-body' },
      h('div', { class: 'ob-step-head' }, h('span', { class: 'ob-step-title', text: s.title }), badge(s.system, s.skip ? 'dim' : SYSTEM_TONE[s.system] || 'dim'), s.skip ? badge('Skipped', 'dim') : null),
      h('div', { class: 'muted small', text: [s.identity ? 'as ' + s.identity : '', s.target ? 'on ' + s.target : ''].filter(Boolean).join(' · ') }),
      h('ul', { class: 'ob-actions' }, (s.actions || []).map((a) => h('li', { text: a })))))));

  const side = h('div', { class: 'ob-side' });
  const card = (title, ...body) => h('section', { class: 'card' }, h('h3', { text: title }), ...body);
  side.append(card('Licenses', (p.licenses || []).length
    ? h('ul', { class: 'ob-list', id: 'ob-licenses' }, p.licenses.map((l) => h('li', null, h('span', { class: 'lic' }, h('span', { text: l.skuPartNumber || l.skuId })),
      h('span', { class: 'muted small', text: `${l.available} free` + ((l.disabledPlans || []).length ? ` · without ${l.disabledPlans.join(', ')}` : '') }))))
    : h('p', { class: 'muted small', text: p.onPremisesOnly ? 'None: this plan is for Active Directory only.' : 'None assigned directly (group-based licensing may apply).' })));
  side.append(card('Cloud groups', (p.cloudGroups || []).length
    ? h('div', { class: 'chips-inline' }, p.cloudGroups.map((g) => h('span', { class: 'gchip cloud', text: g.name })))
    : h('p', { class: 'muted small', text: 'None' })));
  const dl = h('dl', { class: 'cloud-facts' });
  for (const [k, v] of [['Usage location', p.usageLocation], ['Mailbox model', MAILBOX[p.mailboxModel] || p.mailboxModel], ['Remote routing address', p.remoteRoutingAddress], ['Manager', p.manager ? rdnName(p.manager) : '']]) {
    if (v) dl.append(h('dt', { text: k }), h('dd', { text: v }));
  }
  side.append(card('Microsoft 365 and mail', dl.childNodes.length ? dl : h('p', { class: 'muted small', text: 'No cloud settings for this plan.' })));
  const changes = p.ad.changes || [];
  side.append(card(`Active Directory changes (${changes.length})`, h('ul', { class: 'ob-ad', id: 'ob-ad' }, changes.map((c) => h('li', null,
    h('span', { class: 'kind-tag ' + c.kind, text: c.kind.replace('-', ' ') }), h('span', { text: c.summary }))))));

  const checks = h('details', { class: 'card ob-review-checks' }, h('summary', null, h('h3', { text: 'Checks' }), h('span', { class: 'count', text: `${(p.checks.checks || []).length} run, ${plural(p.checks.warnings || 0, 'warning')}` })));
  const cbox = h('div');
  drawChecks(cbox, p.checks, false);
  checks.append(cbox);

  page.append(h('div', { class: 'ob-review' }, h('div', { class: 'ob-main' }, h('label', { class: 'ticket' }, 'Ticket reference', ticket,
    h('span', { class: 'muted small', text: 'Recorded with every step; changing it rebuilds the plan.' })), meta, h('h3', { class: 'ob-h', text: 'What the job does' }), steps, checks), side));
  const start = h('button', { type: 'button', class: p.blocked ? 'ghost' : 'primary', id: 'ob-start', disabled: p.blocked }, p.blocked ? 'Blocked' : 'Start onboarding');
  start.addEventListener('click', () => startJob(p, start));
  page.append(h('div', { class: 'ob-foot' }, h('button', { type: 'button', class: 'ghost', id: 'ob-back', onclick: review.back }, icon('back'), 'Back to the form'),
    h('span', { class: 'muted small grow', text: p.blocked ? 'Fix the blocking items, then review again.' : 'The job runs step by step and records every step. A temporary password is shown to you once.' }), start));
  if (keepTicket) { const t = $('#ob-ticket'); t.focus(); t.setSelectionRange(t.value.length, t.value.length); }
}

const MAILBOX = { 'cloud-only': 'Cloud only (the license creates the mailbox)', 'hybrid-server': 'Hybrid with Exchange servers', 'hybrid-tools': 'Hybrid with the Exchange management tools' };

function fact(label, value) {
  return h('div', { class: 'fact' }, h('span', { class: 'fact-label', text: label }), h('span', { class: 'fact-value', text: value || '' }));
}

async function startJob(p, btn) {
  btn.disabled = true;
  clear(btn).append(spinner(), ' Starting');
  try {
    const j = await call('StartOnboarding', p.id, p.hash, false);
    review = null;
    remember(j);
    watch(j.id);
    nav.openJob(j.id);
  } catch (e) {
    clear(btn).append('Start onboarding');
    btn.disabled = false;
    toast(errText(e), 'crit');
  }
}

// ---- Jobs: cache, polling and secrets -----------------------------------------------------

const jobs = new Map(); // id -> JobView (latest)
const timers = new Map();
const secrets = new Map(); // id -> { password, seen }
let openId = '';

function remember(j) {
  if (j.password) secrets.set(j.id, { password: j.password, seen: false });
  const old = jobs.get(j.id);
  jobs.set(j.id, { ...j, password: '' });
  if (openId === j.id) drawJob();
  else if (old && old.running && !j.running) toast(`${j.title}: ${STATE_TEXT[j.state] || j.state}`, j.state === 'done' ? 'ok' : j.state === 'failed' ? 'crit' : 'info');
  updateNavCount();
}

/** watch polls a running job every 1.5 s until it stops, on any page. */
function watch(id) {
  if (timers.has(id)) return;
  const tick = async () => {
    try {
      const j = await call('Job', id);
      remember(j);
      if (!j.running) { timers.delete(id); return; }
    } catch {
      // Locked or signed out: try again; the lock screen handles the session.
    }
    timers.set(id, setTimeout(tick, 1500));
  };
  timers.set(id, setTimeout(tick, 700));
}

export function resetJobs() {
  for (const t of timers.values()) clearTimeout(t);
  timers.clear();
  jobs.clear();
  secrets.clear();
  openId = '';
  updateNavCount();
}

function updateNavCount() {
  const n = [...jobs.values()].filter((j) => j.running).length;
  const el = $('.nav-count[data-count="jobs"]');
  if (el) el.textContent = n ? n + ' running' : '';
}

// ---- Jobs page ------------------------------------------------------------------------------

let countdown = 0;

/** showJobs lists the session's jobs, or one job's progress when id is set. */
export async function showJobs(id) {
  forgetSeen();
  openId = id || '';
  clearInterval(countdown);
  if (openId) {
    if (!jobs.has(openId)) {
      try { remember(await call('Job', openId)); } catch (e) { clear($('#page-jobs')).append(h('p', { class: 'error', text: errText(e) })); return; }
    }
    const j = jobs.get(openId);
    if (j && j.running) watch(openId);
    drawJob();
    countdown = setInterval(() => { if (openId && $('#page-jobs') && !$('#page-jobs').hidden) drawTimelineOnly(); }, 1000);
    return;
  }
  const page = clear($('#page-jobs'));
  page.append(h('div', { class: 'page-head' }, h('div', null, h('h2', { text: 'Jobs' }),
    h('p', { class: 'muted', text: 'Onboarding jobs started in this console session. Every step is also in the change records.' })),
    h('div', { class: 'page-tools' }, h('button', { type: 'button', class: 'ghost', onclick: () => showJobs() }, icon('refresh'), 'Refresh'))));
  let list = [];
  try { list = (await call('Jobs')) || []; } catch (e) { page.append(h('p', { class: 'error', text: errText(e) })); return; }
  for (const j of list) { remember(j); if (j.running) watch(j.id); }
  if (!list.length) { page.append(emptyState('records', 'No jobs yet', 'Onboard a starter from New object to start one.')); return; }
  page.append(h('table', { class: 'grid simple', id: 'jobs-table' }, h('thead', null, h('tr', null, ['Job', 'State', 'Started', 'Technician', 'Ticket'].map((t) => h('th', { text: t })))),
    h('tbody', null, list.map((j) => {
      const tr = h('tr', { class: 'rec-row', tabindex: '0', dataset: { id: j.id } },
        h('td', null, h('div', { class: 'cell-name' }, icon('user', 'kind user'), h('span', { class: 'name', text: j.title }))),
        h('td', null, badge(STATE_TEXT[j.state] || j.state, STATE_TONE[j.state] || 'dim')),
        h('td', { class: 'nowrap', title: j.started, text: ago(j.started) }),
        h('td', { text: j.technician }), h('td', { text: j.ticket || '' }));
      tr.addEventListener('click', () => nav.openJob(j.id));
      tr.addEventListener('keydown', (e) => { if (e.key === 'Enter') nav.openJob(j.id); });
      return tr;
    }))));
}

/** forgetSeen wipes passwords the technician has already been shown, once they leave the job. */
function forgetSeen() {
  for (const [id, s] of secrets) if (s.seen && id !== openId) secrets.delete(id);
}
export function leaveJobs() { const was = openId; openId = ''; clearInterval(countdown); if (was) forgetSeen(); }

function drawJob() {
  const j = jobs.get(openId);
  const page = $('#page-jobs');
  if (!j || !page) return;
  const scroll = page.scrollTop;
  clear(page);
  page.append(h('div', { class: 'page-head' }, h('div', null,
    h('button', { type: 'button', class: 'link-btn back-link', onclick: () => nav.openJob('') }, icon('back'), 'All jobs'),
    h('h2', { id: 'job-title', text: j.title }),
    h('p', { class: 'muted small', text: [`Started ${shortDate(j.started)} by ${j.technician}`, j.dc ? 'on ' + j.dc : '', j.ticket ? 'ticket ' + j.ticket : '', 'record job ' + j.recordJob].filter(Boolean).join(' · ') })),
  h('div', { class: 'page-tools' }, badge(STATE_TEXT[j.state] || j.state, STATE_TONE[j.state] || 'dim'), stepper(2))));
  const sec = secrets.get(j.id);
  if (sec) page.append(secretBox(j, sec));
  if (j.error && !j.running) page.append(h('div', { class: 'note crit', role: 'alert' }, icon('alert'), h('span', { text: j.error })));
  const wrap = h('div', { class: 'job-layout' }, h('div', { class: 'job-main' }, h('ol', { class: 'timeline-job', id: 'job-steps' }, j.steps.map(stepItem))), jobSide(j));
  page.append(wrap);
  page.scrollTop = scroll;
}

function drawTimelineOnly() {
  const j = jobs.get(openId);
  const list = $('#job-steps');
  if (!j || !list) return;
  const waiting = j.steps.some((s) => s.state === 'waiting');
  if (!waiting) return;
  list.replaceWith(h('ol', { class: 'timeline-job', id: 'job-steps' }, j.steps.map(stepItem)));
}

function stepItem(s) {
  const li = h('li', { class: 'job-step ' + s.state, dataset: { id: s.id, state: s.state } },
    h('span', { class: 'job-dot', 'aria-hidden': 'true' }, s.state === 'done' ? icon('check') : s.state === 'failed' ? icon('x') : s.state === 'skipped' ? icon('minus') : null),
    h('div', { class: 'job-step-body' },
      h('div', { class: 'ob-step-head' }, h('span', { class: 'ob-step-title', text: s.title }), badge(s.system, s.state === 'skipped' ? 'dim' : SYSTEM_TONE[s.system] || 'dim'),
        h('span', { class: 'job-state ' + s.state, text: STATE_TEXT[s.state] || s.state })),
      h('div', { class: 'muted small', text: [s.identity ? 'as ' + s.identity : '', s.target ? 'on ' + s.target : ''].filter(Boolean).join(' · ') })));
  const body = li.querySelector('.job-step-body');
  if (s.state === 'waiting') {
    const next = Date.parse(s.nextCheck || '');
    const secs = Number.isNaN(next) ? null : Math.max(0, Math.ceil((next - Date.now()) / 1000));
    body.append(h('div', { class: 'job-wait', id: 'job-wait' }, h('span', { class: 'progress', 'aria-hidden': 'true' }, h('span')),
      h('span', { text: [s.detail || 'Waiting', secs === null ? '' : `Next check in ${plural(secs, 'second')}`, s.attempts ? `attempt ${s.attempts}` : '',
        s.deadline ? `gives up at ${shortDate(s.deadline)}` : ''].filter(Boolean).join(' · ') })));
  } else if (s.state === 'running') {
    body.append(h('div', { class: 'job-detail muted small' }, spinner(), ' Running'));
  } else if (s.detail) {
    body.append(h('div', { class: 'job-detail', text: s.detail }));
  }
  if (s.error) body.append(h('div', { class: 'error small', text: s.error }));
  if (s.finished && (s.state === 'done' || s.state === 'failed')) body.append(h('div', { class: 'dim small', text: 'Finished ' + shortDate(s.finished) }));
  return li;
}

function jobSide(j) {
  const side = h('div', { class: 'job-side' });
  const done = j.state === 'done' && !j.running;
  if (j.running) {
    side.append(h('section', { class: 'card' }, h('h3', { text: 'In progress' }), h('p', { class: 'muted small', text: 'The job keeps running if you open another page; come back here or to Jobs to follow it.' })));
  }
  if (!j.running && j.canContinue) {
    const btn = h('button', { type: 'button', class: 'primary', id: 'job-continue' }, icon('refresh'), 'Continue');
    btn.addEventListener('click', async () => {
      btn.disabled = true;
      try { remember(await call('ContinueJob', j.id)); watch(j.id); } catch (e) { toast(errText(e), 'crit'); btn.disabled = false; }
    });
    side.append(h('section', { class: 'card' }, h('h3', { text: j.state === 'waiting' ? 'Waiting' : 'Stopped' }),
      h('p', { class: 'muted small', text: j.state === 'waiting' ? 'The job stopped waiting before the cloud side was ready. Continue checks again and runs only what is still to do.'
        : 'A step failed. Fix the cause, then Continue: it checks again and runs only what is still to do.' }), btn));
  }
  if (done) {
    const sheet = h('button', { type: 'button', class: 'ghost', id: 'job-sheet', disabled: !j.sheetReady, onclick: () => openSheet(j.id) }, icon('records'), 'Print starter sheet');
    side.append(h('section', { class: 'card job-summary', id: 'job-summary' }, h('h3', null, icon('check'), ' Onboarded'),
      h('p', { class: 'small', text: `${j.title.replace(/^Onboarding /, '')} is ready. Every step is in the change records under job ${j.recordJob}.` }),
      h('div', { class: 'job-buttons' },
        j.object ? h('button', { type: 'button', class: 'primary', id: 'job-open', onclick: () => nav.openObject(j.object) }, icon('user'), 'Open user') : null,
        sheet,
        h('button', { type: 'button', class: 'ghost', id: 'job-new', onclick: () => nav.newStarter() }, icon('plus'), 'New starter'))));
  }
  return side;
}

function secretBox(j, sec) {
  // The job view redraws as it polls; whether the password is revealed stays with it.
  const value = h('code', { class: 'secret' + (sec.shown ? '' : ' masked'), id: 'job-secret', text: sec.shown ? sec.password : '•'.repeat(12) });
  const reveal = h('button', { type: 'button', class: 'ghost small-btn', onclick: () => {
    sec.shown = !sec.shown;
    value.textContent = sec.shown ? sec.password : '•'.repeat(12);
    value.classList.toggle('masked', !sec.shown);
    reveal.textContent = sec.shown ? 'Hide' : 'Reveal';
  } }, sec.shown ? 'Hide' : 'Reveal');
  sec.seen = true;
  return h('div', { class: 'secrets', id: 'job-secrets' }, h('div', { class: 'secrets-title' }, icon('key'), 'Temporary password'),
    h('p', { class: 'muted small', text: 'Shown once and not recorded anywhere, and never on the starter sheet. Give it to the starter in person or through a separate channel; Windows asks for a new password at the first sign-in.' }),
    h('div', { class: 'secret-row' }, h('span', { class: 'secret-for', text: j.object ? rdnName(j.object) : j.title }), value, reveal,
      h('button', { type: 'button', class: 'ghost small-btn', onclick: async () => toast(await copyText(sec.password) ? 'Copied to the clipboard' : 'Copy is not available; reveal and type it instead') }, 'Copy'),
      h('button', { type: 'button', class: 'ghost small-btn', id: 'job-secret-done', onclick: () => { secrets.delete(j.id); drawJob(); } }, 'I have it')));
}

// ---- Starter sheet ------------------------------------------------------------------------------

async function openSheet(jobId) {
  let s;
  try { s = await call('StarterSheet', jobId); } catch (e) { toast(errText(e), 'crit'); return; }
  const box = clear($('#print-sheet'));
  const row = (k, v) => (v ? [h('dt', { text: k }), h('dd', { text: v })] : null);
  box.append(h('div', { class: 'sheet-tools' }, h('span', { class: 'muted small grow', text: 'Starter sheet for the manager. It never contains the password.' }),
    h('button', { type: 'button', class: 'primary small-btn', id: 'sheet-print', onclick: () => window.print() }, 'Print'),
    h('button', { type: 'button', class: 'ghost small-btn', id: 'sheet-close', onclick: closeSheet }, 'Close')),
  h('article', { class: 'sheet', id: 'sheet' },
    h('header', { class: 'sheet-head' }, h('div', null, h('div', { class: 'sheet-kicker', text: 'Welcome' }), h('h1', { text: s.name }), s.title ? h('p', { text: [s.title, s.department].filter(Boolean).join(', ') }) : null),
      h('div', { class: 'sheet-brand' }, h('img', { src: 'favicon.png', width: '28', height: '28', alt: '' }), h('span', { text: 'ZTG Directory' }))),
    h('dl', { class: 'sheet-facts' }, row('Sign-in name', s.signInName), row('Account', s.account), row('Email', s.email), row('Manager', s.manager ? rdnName(s.manager) : ''),
      row('Mailbox', s.mailbox), row('Ticket', s.ticket)),
    h('h2', { text: 'Access' }),
    h('dl', { class: 'sheet-facts' }, row('Groups', (s.groups || []).join(', ')), row('Licenses', (s.licenses || []).join(', '))),
    h('h2', { text: 'First sign-in' }),
    h('ol', { class: 'sheet-steps' }, (s.firstLogon || []).map((t) => h('li', { text: t }))),
    h('footer', { class: 'sheet-foot', text: `Prepared ${shortDate(s.prepared)} · job ${s.job}` })));
  box.hidden = false;
  document.body.classList.add('printing-sheet');
  $('#sheet-close').focus();
}

function closeSheet() {
  $('#print-sheet').hidden = true;
  clear($('#print-sheet'));
  document.body.classList.remove('printing-sheet');
}
document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && document.body.classList.contains('printing-sheet')) closeSheet(); });
