// The jobs dashboard. Plain DOM, no framework and no build step: the file is
// embedded in the application's binary as it is written here.
//
// One rule runs through all of it. A payload, an error message and a log line
// are text somebody else wrote, so nothing below ever assigns markup: h() and
// svg() build elements, and every string goes in as a text node.
'use strict';
(() => {
  const STATUSES = ['waiting', 'delayed', 'processing', 'completed', 'failed'];
  const WORD = { waiting: 'Waiting', delayed: 'Delayed', processing: 'Running', completed: 'Completed', failed: 'Failed' };
  const PAGE = 50;
  const POLL = 5000;
  // What Management.Pause writes into delayUntil: JavaScript's largest safe integer.
  const NEVER = 9007199254740991;

  // ── Elements ────────────────────────────────────────────────────────────

  function fill(el, kids) {
    for (const kid of kids.flat(Infinity)) {
      if (kid == null || kid === false) continue;
      el.append(kid.nodeType ? kid : document.createTextNode(String(kid)));
    }
    return el;
  }
  function h(tag, attrs, ...kids) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false || k === 'value') continue;
      if (k === 'class') el.className = v;
      else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
      else el.setAttribute(k, v === true ? '' : v);
    }
    fill(el, kids);
    // After the children: a <select> has no value until its options exist.
    if (attrs && attrs.value != null) el.value = attrs.value;
    return el;
  }
  function svg(tag, attrs, ...kids) {
    const el = document.createElementNS('http://www.w3.org/2000/svg', tag);
    for (const [k, v] of Object.entries(attrs || {})) el.setAttribute(k, v);
    return fill(el, kids);
  }

  // ── Words for numbers and times ─────────────────────────────────────────

  const pad = (n) => String(n).padStart(2, '0');
  const count = (n) => Number(n || 0).toLocaleString('en-US');
  const plural = (n, one, many) => count(n) + ' ' + (n === 1 ? one : many || one + 's');
  function clock(ms) {
    const d = new Date(ms);
    return pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
  }
  const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
  // Today is a clock time; any other day says which day.
  function when(ms) {
    if (!ms) return null;
    const d = new Date(ms), now = new Date();
    if (d.toDateString() === now.toDateString()) return clock(ms);
    const year = d.getFullYear() === now.getFullYear() ? '' : ' ' + d.getFullYear();
    return MONTHS[d.getMonth()] + ' ' + d.getDate() + year + ', ' + pad(d.getHours()) + ':' + pad(d.getMinutes());
  }
  function span(seconds) {
    const s = Math.max(0, Math.round(seconds));
    if (s < 60) return s + ' s';
    if (s < 3600) return Math.floor(s / 60) + ' m ' + pad(s % 60) + ' s';
    if (s < 86400) return Math.floor(s / 3600) + ' h ' + pad(Math.floor((s % 3600) / 60)) + ' m';
    return Math.floor(s / 86400) + ' d ' + Math.floor((s % 86400) / 3600) + ' h';
  }
  const ago = (ms) => span((Date.now() - ms) / 1000) + ' ago';
  const millis = (ms) => (ms % 1000 === 0 ? span(ms / 1000) : count(ms) + ' ms');
  const stamp = (ms) => (ms ? h('time', { datetime: new Date(ms).toISOString(), title: new Date(ms).toString() }, when(ms)) : dash());
  const dash = () => h('span', { class: 'zero', 'aria-label': 'none' }, '—');
  const figure = (n) => h('span', { class: n ? 'num' : 'num zero' }, count(n));

  // ── The server ──────────────────────────────────────────────────────────

  async function api(path, opts = {}) {
    const init = { method: opts.method || 'GET', headers: {}, credentials: 'same-origin' };
    // Every request that changes something carries this header; the server
    // refuses one without it, which is what keeps another site's form out.
    if (init.method !== 'GET') init.headers['X-Hound-Dashboard'] = '1';
    if (opts.raw != null) {
      init.headers['Content-Type'] = 'application/json';
      init.body = opts.raw;
    }
    const res = await fetch(path, init);
    const text = await res.text();
    let body = null;
    try { body = text ? JSON.parse(text) : null; } catch { /* not JSON: the text is the message */ }
    if (!res.ok) {
      const err = new Error((body && body.error) || text || res.status + ' ' + res.statusText);
      err.status = res.status;
      throw err;
    }
    return body;
  }
  const seg = encodeURIComponent;
  const jobsHref = (queue, status) => '#/jobs/' + (queue ? seg(queue) : '~all') + '/' + (status || 'all');
  const jobHref = (queue, id) => '#/job/' + seg(queue) + '/' + seg(id);
  const jobPath = (queue, id) => 'api/jobs/' + seg(queue) + '/' + seg(id);

  // ── State ───────────────────────────────────────────────────────────────

  const S = {
    route: { view: 'overview' },
    ov: null, ovErr: null, ovAt: 0, live: false,
    fails: null, failsErr: null,
    list: { key: '', rows: [], more: false, loading: false, loaded: false, err: null },
    job: { key: '', rec: null, loading: false, err: null, gone: false, busy: false, said: null, confirm: false },
    run: null, prefill: null,
  };
  const view = document.getElementById('view');

  function parseRoute() {
    let parts;
    try { parts = location.hash.replace(/^#\/?/, '').split('/').map(decodeURIComponent); } catch { parts = []; }
    switch (parts[0]) {
      case 'jobs':
        return { view: 'jobs', queue: parts[1] && parts[1] !== '~all' ? parts[1] : '', status: STATUSES.includes(parts[2]) ? parts[2] : '' };
      case 'job':
        return { view: 'job', queue: parts[1] || '', id: parts[2] || '' };
      case 'run':
        return { view: 'run', event: parts[1] || '' };
      default:
        return { view: 'overview' };
    }
  }

  // ── Loading ─────────────────────────────────────────────────────────────

  async function loadOverview() {
    try {
      const failedBefore = S.ov ? totalFailed(S.ov) : -1;
      S.ov = await api('api/overview');
      S.ovErr = null;
      S.ovAt = Date.now();
      if (totalFailed(S.ov) !== failedBefore) loadFails();
    } catch (err) {
      S.ovErr = err.message;
    }
    chrome();
    // The run form is painted once and then left alone: it holds what
    // somebody is typing.
    if (S.route.view === 'overview' || S.route.view === 'jobs' || (S.route.view === 'run' && !S.run)) render();
  }
  const totalFailed = (ov) => ov.queues.reduce((n, q) => n + q.failed, 0);

  async function loadFails() {
    try {
      S.fails = await api('api/jobs?status=failed&limit=5');
      S.failsErr = null;
    } catch (err) {
      S.failsErr = err.message;
    }
    if (S.route.view === 'overview') render();
  }

  // The first page again, as long as it has grown: a refresh never takes rows
  // away from somebody who pressed "Load more".
  async function loadList(more) {
    const r = S.route, L = S.list, key = L.key;
    const offset = more ? L.rows.length : 0;
    const limit = more ? PAGE : Math.max(PAGE, L.rows.length);
    L.loading = true;
    try {
      const q = new URLSearchParams({ limit: String(limit + 1), offset: String(offset) });
      if (r.queue) q.set('queue', r.queue);
      if (r.status) q.set('status', r.status);
      const rows = await api('api/jobs?' + q);
      if (S.list.key !== key) return; // the route moved on while this was in flight
      L.more = rows.length > limit;
      const page = rows.slice(0, limit);
      L.rows = more ? L.rows.concat(page) : page;
      L.err = null;
    } catch (err) {
      if (S.list.key !== key) return;
      L.err = err.message;
    }
    L.loading = false;
    L.loaded = true;
    if (S.route.view === 'jobs') render();
  }

  async function loadJob() {
    const J = S.job, key = J.key, r = S.route;
    J.loading = true;
    try {
      const rec = await api(jobPath(r.queue, r.id));
      if (S.job.key !== key) return;
      J.rec = rec; J.err = null; J.gone = false;
    } catch (err) {
      if (S.job.key !== key) return;
      if (err.status === 404) { J.gone = true; J.err = null; } else J.err = err.message;
    }
    J.loading = false;
    if (S.route.view === 'job') render();
  }

  // ── Live: the job-finished stream ───────────────────────────────────────

  let refresh = 0;
  function listen() {
    const es = new EventSource('api/events');
    es.onopen = () => { S.live = true; chrome(); if (S.route.view === 'overview') renderSoon(); };
    es.onerror = () => { S.live = false; if (S.route.view === 'overview') renderSoon(); };
    es.addEventListener('job.finished', (e) => {
      let f;
      try { f = JSON.parse(e.data); } catch { return; }
      // The strip and the list move at once, from this event alone; the
      // counts wait for the next poll, so a burst of jobs costs no reads.
      if (S.ov) {
        const now = Date.now();
        slide(S.ov.runs, now);
        const bins = f.status === 'failed' ? S.ov.runs.failed : S.ov.runs.completed;
        bins[bins.length - 1]++;
        S.ov.recent.unshift({ jobId: f.jobId, queue: f.queue, status: f.status, error: f.error, at: now });
        S.ov.recent.length = Math.min(S.ov.recent.length, 40);
      }
      if (S.route.view === 'overview') renderSoon();
      if (S.route.view === 'job' && f.jobId === S.route.id && f.queue === S.route.queue) loadJob();
      clearTimeout(refresh);
      refresh = setTimeout(() => {
        if (f.status === 'failed') loadFails();
        if (S.route.view === 'jobs') loadList(false);
      }, 1200);
    });
  }
  // slide moves the strip's window up to now, dropping the bins that left it.
  function slide(runs, now) {
    const bin = runs.binSeconds * 1000;
    while (now >= runs.start + runs.completed.length * bin) {
      runs.completed.shift(); runs.completed.push(0);
      runs.failed.shift(); runs.failed.push(0);
      runs.start += bin;
    }
  }

  // ── Chrome: the rail, the tab title ─────────────────────────────────────

  function chrome() {
    const r = S.route;
    const at = r.view === 'run' ? 'run'
      : r.view === 'overview' ? 'overview'
      : r.view === 'jobs' && !r.queue && r.status === 'failed' ? 'failed' : 'jobs';
    for (const a of document.querySelectorAll('.rail [data-nav]')) {
      if (a.dataset.nav === at) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
    }
    const failed = S.ov ? totalFailed(S.ov) : 0;
    const badge = document.getElementById('failed-count');
    badge.hidden = failed === 0;
    badge.textContent = failed > 99 ? '99+' : String(failed);
    badge.setAttribute('aria-label', plural(failed, 'failed job'));
    document.title = (failed ? '(' + failed + ' failed) ' : '') + (S.ov ? S.ov.title : 'Jobs');
  }

  // ── Rendering ───────────────────────────────────────────────────────────

  let queued = false, lastPaint = 0;
  function renderSoon() {
    if (queued) return;
    queued = true;
    // Four paints a second at most: a queue draining a thousand jobs is a
    // thousand events, and the eye wants none of the frames in between.
    setTimeout(() => requestAnimationFrame(() => { queued = false; render(); }), Math.max(0, 250 - (Date.now() - lastPaint)));
  }
  function render() {
    lastPaint = Date.now();
    const r = S.route;
    const body = r.view === 'jobs' ? viewJobs() : r.view === 'job' ? viewJob() : r.view === 'run' ? viewRun() : viewOverview();
    view.replaceChildren(...[body].flat(Infinity).filter(Boolean));
    drawStrip();
  }
  const failure = (what, message, retry) => h('p', { class: 'error', role: 'alert' },
    'Couldn’t load ' + what + ': ' + message, ' ', h('button', { class: 'link', type: 'button', onclick: retry }, 'Retry'));
  const pill = (kind, text) => h('span', { class: 'pill ' + kind }, text);
  // over: the job has run to an end, so it has a finish and no due time.
  const over = (job) => job.status === 'completed' || job.status === 'failed';
  function statusPill(job) {
    if (job.paused) return pill('paused', 'Paused');
    return pill(job.status === 'failed' ? 'failed' : '', WORD[job.status] || job.status);
  }

  // ── Overview ────────────────────────────────────────────────────────────

  function viewOverview() {
    const ov = S.ov;
    if (!ov) {
      return [
        h('div', { class: 'title' }, h('div', null, h('h1', null, h('span', null, 'Jobs')))),
        S.ovErr ? failure('the queues', S.ovErr, loadOverview) : h('p', { class: 'muted' }, 'Loading…'),
      ];
    }
    slide(ov.runs, Date.now());
    const done = ov.runs.completed.reduce((a, b) => a + b, 0);
    const failed = ov.runs.failed.reduce((a, b) => a + b, 0);
    const paused = ov.queues.filter((q) => q.paused);
    const lastFail = ov.recent.find((f) => f.status === 'failed');

    let state, finding;
    if (failed) {
      state = pill('failed', 'Failing');
      finding = [plural(failed, 'job') + ' failed in the last 15 minutes',
        lastFail ? [', the latest on ', h('b', null, lastFail.queue)] : null, '. ',
        h('a', { href: jobsHref('', 'failed') }, 'Review the failures')];
    } else if (paused.length) {
      const held = paused.reduce((n, q) => n + q.waiting + q.delayed, 0);
      state = pill('paused', 'Paused');
      finding = [paused.map((q) => q.name).join(', '), paused.length === 1 ? ' is' : ' are', ' paused, holding ', plural(held, 'job'), '.'];
    } else {
      state = pill('', ov.running ? 'Healthy' : 'Not running');
      finding = ['Nothing has failed in the last 15 minutes. ', done ? plural(done, 'job') + ' finished.' : 'Nothing has finished either.'];
    }

    return [
      h('div', { class: 'title' },
        h('div', null,
          h('h1', null, h('span', null, ov.title), state),
          h('p', { class: 'finding' }, finding),
          h('p', { class: 'meta' },
            h('span', null, ov.running ? 'Runs ' + ov.concurrency + ' at once in this process' : 'No workers in this process'),
            h('span', null, 'Up ' + span(ov.uptimeSeconds)),
            h('span', null, S.live ? 'Live' : 'Reconnecting…'),
            h('span', null, 'Updated ', h('time', null, clock(S.ovAt))),
            S.ovErr ? h('span', { class: 'neg' }, 'Last refresh failed: ' + S.ovErr) : null)),
        ov.readOnly ? null : h('div', { class: 'actions' }, h('a', { class: 'btn primary', href: '#/run' }, 'Run a job'))),

      h('div', { class: 'grid' },
        h('section', { class: 'card chart' },
          h('header', null, h('h2', null, 'Finished in the last 15 minutes'),
            h('div', { class: 'legend' }, h('span', null, h('i'), 'Completed ', h('span', { class: 'num' }, count(done))),
              h('span', null, h('i', { class: 'failed' }), 'Failed ', h('span', { class: 'num' }, count(failed))))),
          h('div', { id: 'strip' }),
          done + failed ? null : h('p', { class: 'strip-note' }, 'Nothing has finished in the last 15 minutes.')),
        cardFails(ov)),

      h('div', { class: 'grid' }, cardQueues(ov), cardRecent(ov)),
      cardRegistered(ov),
    ];
  }

  function cardFails(ov) {
    const total = totalFailed(ov);
    let body;
    if (S.failsErr) body = failure('the failed jobs', S.failsErr, loadFails);
    else if (!S.fails) body = h('p', { class: 'muted' }, 'Loading…');
    else if (!S.fails.length) body = h('p', { class: 'empty' }, 'No failed job is on record.');
    else {
      body = h('ul', { class: 'fails' }, S.fails.map((j) => {
        const last = j.errors && j.errors[j.errors.length - 1];
        return h('li', null, h('a', { href: jobHref(j.queue, j.id) },
          h('span', { class: 'line' }, h('b', null, j.name || j.id), h('time', null, ago(j.lastRun || j.timestamp))),
          h('p', null, j.queue, last ? ' · ' + last.message : '')));
      }));
    }
    return h('section', { class: 'card' },
      h('header', null, h('h2', null, 'Failed jobs'),
        total ? h('a', { class: 'link', href: jobsHref('', 'failed') }, 'View all ' + count(total)) : null),
      body);
  }

  function cardQueues(ov) {
    const cell = (q, status) => h('td', { class: 'num opt' },
      q[status] ? h('a', { href: jobsHref(q.name, status), class: status === 'failed' ? 'num neg' : 'num' }, count(q[status])) : figure(0));
    return h('section', { class: 'card flush' },
      h('header', null, h('h2', null, 'Queues'), h('span', { class: 'note' }, plural(ov.queues.length, 'queue'))),
      ov.queues.length ? h('table', null,
        h('thead', null, h('tr', null,
          h('th', null, 'Queue'), h('th', null, 'State'),
          h('th', { class: 'num opt' }, 'Waiting'), h('th', { class: 'num opt' }, 'Delayed'), h('th', { class: 'num opt' }, 'Running'),
          h('th', { class: 'num opt' }, 'Completed'), h('th', { class: 'num opt' }, 'Failed'),
          ov.readOnly ? null : h('th', { class: 'end' }, h('span', { hidden: true }, 'Action')))),
        h('tbody', null, ov.queues.map((q) => h('tr', null,
          h('td', { class: 'id-cell' }, h('a', { href: jobsHref(q.name, '') }, h('b', null, q.name)),
            h('span', { class: 'sub phone' }, count(q.waiting + q.delayed + q.processing) + ' queued · ' + count(q.failed) + ' failed')),
          h('td', null, pill(q.paused ? 'paused' : '', q.paused ? 'Paused' : 'Running')),
          cell(q, 'waiting'), cell(q, 'delayed'), cell(q, 'processing'), cell(q, 'completed'), cell(q, 'failed'),
          ov.readOnly ? null : h('td', { class: 'end' },
            h('button', { class: 'btn small', type: 'button', onclick: (e) => toggleQueue(q, e.currentTarget) }, q.paused ? 'Resume' : 'Pause'))))))
        : h('p', { class: 'empty' }, 'No queue has a handler or a job yet.'));
  }
  async function toggleQueue(q, button) {
    button.disabled = true;
    try {
      await api('api/queues/' + seg(q.name) + '/' + (q.paused ? 'resume' : 'pause'), { method: 'POST' });
    } catch (err) {
      S.ovErr = err.message;
    }
    await loadOverview();
  }

  function cardRecent(ov) {
    // As many rows as the queues table is tall, so the two cards end level:
    // its 36px header and 42px rows against this list's 28px pitch.
    const rows = Math.min(10, Math.max(4, Math.floor((36 + 42 * ov.queues.length) / 28)));
    const recent = ov.recent.slice(0, rows);
    return h('section', { class: 'card' },
      h('header', null, h('h2', null, 'Just finished'), h('a', { class: 'link', href: jobsHref('', '') }, 'All jobs')),
      recent.length ? h('ol', { class: 'feed' }, recent.map((f) => h('li', null,
        h('i', { class: 'dot ' + f.status, title: WORD[f.status] }),
        h('a', { class: 'id', href: jobHref(f.queue, f.jobId), title: f.error || f.jobId }, f.jobId),
        h('span', { class: 'q' }, f.queue), h('time', null, clock(f.at)))))
        : h('p', { class: 'empty' }, 'Nothing has finished since this process started.'));
  }

  function cardRegistered(ov) {
    const limits = (j) => {
      const parts = [];
      if (j.concurrency) parts.push(j.concurrency + ' at once');
      if (j.attempts) parts.push(plural(j.attempts, 'retry', 'retries'));
      if (j.timeoutMs) parts.push(millis(j.timeoutMs) + ' timeout');
      if (j.debounceMs) parts.push(millis(j.debounceMs) + ' debounce');
      return parts.length ? parts.join(' · ') : dash();
    };
    return h('section', { class: 'card flush' },
      h('header', null, h('h2', null, 'Registered jobs'),
        h('span', { class: 'note' }, plural(ov.jobs.length, 'handler') + ' in this process')),
      ov.jobs.length ? h('table', null,
        h('thead', null, h('tr', null, h('th', null, 'Job'), h('th', { class: 'opt' }, 'Queue'), h('th', { class: 'opt' }, 'Runs'),
          h('th', { class: 'opt' }, 'Limits'), ov.readOnly ? null : h('th', { class: 'end' }, h('span', { hidden: true }, 'Action')))),
        h('tbody', null, ov.jobs.map((j) => h('tr', null,
          h('td', { class: 'id-cell' }, h('b', { class: 'id' }, j.event),
            h('span', { class: 'sub phone' }, j.queue + ' · ' + (j.cron ? j.cron : 'when emitted'))),
          h('td', { class: 'opt' }, h('a', { href: jobsHref(j.queue, '') }, j.queue)),
          h('td', { class: 'opt' }, j.cron
            ? [h('code', null, j.cron), j.nextRun ? h('span', { class: 'muted' }, '  next ', h('time', null, clock(j.nextRun))) : null]
            : h('span', { class: 'muted' }, 'When emitted')),
          h('td', { class: 'opt muted' }, limits(j)),
          ov.readOnly ? null : h('td', { class: 'end' }, h('a', { class: 'btn small', href: '#/run/' + seg(j.event) }, 'Run…'))))))
        : h('p', { class: 'empty' }, 'This process registers no handler. Jobs emitted here are run by a worker elsewhere.'));
  }

  // The run strip: one column per fifteen seconds, failures stacked on top in
  // the one colour the screen keeps for them. Drawn to the card's real width,
  // so the tick labels are never stretched.
  function drawStrip() {
    const host = document.getElementById('strip');
    if (!host || !S.ov) return;
    const runs = S.ov.runs, n = runs.completed.length;
    const W = Math.max(280, host.clientWidth), H = Math.max(170, host.clientHeight);
    const left = 34, right = 2, top = 8, bottom = 22;
    const plotW = W - left - right, plotH = H - top - bottom;
    const peak = Math.max(0, ...runs.completed.map((c, i) => c + runs.failed[i]));
    // Four even steps, the top one above the peak.
    const step = [1, 2, 5, 10, 20, 25, 50, 100, 200, 250, 500, 1000, 2500, 5000, 10000].find((s) => s * 4 > peak) || Math.ceil(peak / 4) + 1;
    const y = (v) => top + plotH - (v / (step * 4)) * plotH;
    const el = svg('svg', { class: 'strip', viewBox: '0 0 ' + W + ' ' + H, role: 'img',
      'aria-label': 'Jobs finished in each 15 seconds of the last 15 minutes' });
    for (let i = 0; i <= 4; i++) {
      const yy = Math.round(y(step * i)) + 0.5;
      el.append(svg('line', { class: i ? 'gridline' : 'base', x1: left, x2: W - right, y1: yy, y2: yy }),
        svg('text', { x: left - 8, y: yy + 4, 'text-anchor': 'end' }, count(step * i)));
    }
    const bw = plotW / n, bar = Math.max(1, Math.floor(bw) - 2);
    const bin = runs.binSeconds * 1000;
    for (let i = 0; i < n; i++) {
      const c = runs.completed[i], f = runs.failed[i];
      if (!c && !f) continue;
      const x = Math.round(left + i * bw + (bw - bar) / 2);
      const yc = y(c), yf = y(c + f);
      const g = svg('g', null, svg('title', null, clock(runs.start + i * bin) + ' — ' + count(c) + ' completed, ' + count(f) + ' failed'));
      if (c) g.append(svg('rect', { class: 'done', x, y: yc, width: bar, height: Math.max(1, top + plotH - yc) }));
      // A 1px seam between the two, when both are there to need one.
      if (f) g.append(svg('rect', { class: 'fail', x, y: yf, width: bar, height: Math.max(1, yc - yf - (c ? 1 : 0)) }));
      el.append(g);
    }
    // A label on every whole five minutes of the clock that the window holds.
    const end = runs.start + n * bin, five = 5 * 60 * 1000;
    for (let t = Math.ceil(runs.start / five) * five; t <= end; t += five) {
      const x = left + ((t - runs.start) / (n * bin)) * plotW;
      const d = new Date(t);
      el.append(svg('text', { x: Math.min(W - right - 16, Math.max(left + 16, x)), y: H - 5, 'text-anchor': 'middle' },
        pad(d.getHours()) + ':' + pad(d.getMinutes())));
    }
    host.replaceChildren(el);
  }

  // ── A queue's jobs ──────────────────────────────────────────────────────

  function viewJobs() {
    const r = S.route, L = S.list, ov = S.ov;
    const queue = ov && r.queue ? ov.queues.find((q) => q.name === r.queue) : null;
    const tally = (status) => (!ov ? null : r.queue ? (queue ? queue[status] : 0) : ov.queues.reduce((n, q) => n + q[status], 0));
    const all = !r.queue;

    const tabs = h('nav', { class: 'tabs', 'aria-label': 'Status' },
      h('a', { href: jobsHref(r.queue, ''), 'aria-current': r.status ? null : 'true' }, 'All',
        tally('total') == null ? null : h('span', { class: 'num' }, count(tally('total')))),
      STATUSES.map((s) => h('a', { href: jobsHref(r.queue, s), 'aria-current': r.status === s ? 'true' : null },
        WORD[s], tally(s) == null ? null : h('span', { class: 'num' + (s === 'failed' && tally(s) ? ' neg' : '') }, count(tally(s))))));

    let body;
    if (L.err && !L.rows.length) body = failure('the jobs', L.err, () => loadList(false));
    else if (!L.loaded) body = h('p', { class: 'muted' }, 'Loading…');
    else if (!L.rows.length) {
      body = h('p', { class: 'empty' }, r.status === 'failed' ? 'No failed job is on record'
        : 'No ' + (r.status ? WORD[r.status].toLowerCase() + ' ' : '') + 'job is on record', r.queue ? ' on ' + r.queue + '.' : '.');
    } else {
      body = [h('table', null,
        h('thead', null, h('tr', null, h('th', null, 'Job'), all ? h('th', { class: 'opt' }, 'Queue') : null, h('th', null, 'Status'),
          h('th', { class: 'num opt' }, 'Retries'), h('th', { class: 'num opt' }, 'Priority'),
          h('th', { class: 'end opt' }, 'Due'), h('th', { class: 'end opt' }, 'Finished'))),
        h('tbody', null, L.rows.map((j) => {
          const last = j.errors && j.errors.length ? j.errors[j.errors.length - 1].message : '';
          const href = jobHref(j.queue, j.id);
          return h('tr', { class: 'go', onclick: (e) => { if (!e.target.closest('a')) location.hash = href; } },
            h('td', { class: 'id-cell two' }, h('a', { href }, h('b', null, j.name || j.id)),
              h('span', { class: last ? 'sub' : 'sub id', title: last || j.id }, last || j.id),
              h('span', { class: 'sub phone' }, [all ? j.queue : null, j.retriedAttempts ? plural(j.retriedAttempts, 'retry', 'retries') : null,
                over(j) ? 'finished ' + when(j.lastRun || j.timestamp) : 'due ' + (j.paused ? 'when resumed' : when(j.delayUntil))].filter(Boolean).join(' · '))),
            all ? h('td', { class: 'opt' }, h('a', { href: jobsHref(j.queue, r.status) }, j.queue)) : null,
            h('td', null, statusPill(j)),
            h('td', { class: 'num opt' }, h('span', { class: j.retriedAttempts ? '' : 'zero' }, j.retriedAttempts), h('span', { class: 'muted' }, ' /' + (j.retriedAttempts + j.retryCount))),
            h('td', { class: 'num opt' }, figure(j.priority)),
            h('td', { class: 'end opt' }, over(j) || j.paused || j.delayUntil >= NEVER ? dash() : stamp(j.delayUntil)),
            h('td', { class: 'end opt' }, over(j) ? stamp(j.lastRun || j.timestamp) : dash()));
        }))),
        h('p', { class: 'more' }, h('span', null, 'Showing ', h('span', { class: 'num' }, count(L.rows.length)),
          tally(r.status || 'total') != null ? [' of ', h('span', { class: 'num' }, count(Math.max(tally(r.status || 'total'), L.rows.length)))] : null),
          L.more ? h('button', { class: 'btn small', type: 'button', disabled: L.loading, onclick: () => loadList(true) }, 'Load more') : null,
          L.err ? h('span', { class: 'neg' }, 'Refresh failed: ' + L.err) : null)];
    }

    return [
      h('div', { class: 'title' },
        h('div', null,
          h('span', { class: 'crumb' }, h('a', { href: '#/' }, 'Overview'), ' / ', r.queue ? h('a', { href: jobsHref('', r.status) }, 'All queues') : 'Jobs'),
          h('h1', null, h('span', null, r.queue || 'All queues'), queue && queue.paused ? pill('paused', 'Paused') : null)),
        h('div', { class: 'actions' },
          ov && ov.queues.length > 1 ? h('span', { class: 'select' }, h('select', { 'aria-label': 'Queue', value: r.queue || '',
            onchange: (e) => { location.hash = jobsHref(e.target.value, r.status); } },
            h('option', { value: '' }, 'All queues'), ov.queues.map((q) => h('option', { value: q.name }, q.name)))) : null,
          queue && !ov.readOnly ? h('button', { class: 'btn', type: 'button', onclick: (e) => toggleQueue(queue, e.currentTarget) },
            queue.paused ? 'Resume queue' : 'Pause queue') : null)),
      tabs, body,
    ];
  }

  // ── One job ─────────────────────────────────────────────────────────────

  function viewJob() {
    const r = S.route, J = S.job, j = J.rec, ro = S.ov && S.ov.readOnly;
    const crumb = h('span', { class: 'crumb' }, h('a', { href: '#/' }, 'Overview'), ' / ',
      h('a', { href: jobsHref(r.queue, j ? j.status : '') }, r.queue), j ? [' / ', WORD[j.status]] : null);
    if (!j) {
      return [h('div', { class: 'title' }, h('div', null, crumb, h('h1', null, h('span', { class: 'id' }, r.id)))),
        J.said ? h('p', { class: 'said' + (J.said.neg ? ' neg' : '') }, J.said.text) : null,
        J.gone ? h('p', { class: 'empty' }, 'This job is not on record. A finished job is kept for the state TTL, and a deleted one is gone.')
          : J.err ? failure('the job', J.err, loadJob) : h('p', { class: 'muted' }, 'Loading…')];
    }

    const active = j.status === 'waiting' || j.status === 'delayed';
    const act = (label, verb, method, said, primary) => h('button', { class: 'btn' + (primary ? ' primary' : ''), type: 'button', disabled: J.busy,
      onclick: () => jobAction(verb, method, said) }, label);
    const actions = ro ? null : h('div', { class: 'actions' },
      j.status === 'failed' ? act('Retry', 'retry', 'POST', 'Queued again under the same id.', true) : null,
      active && !j.paused ? act('Run now', 'promote', 'POST', 'Due now.', true) : null,
      active && !j.paused ? act('Pause', 'pause', 'POST', 'Paused. It will not run until it is resumed.') : null,
      j.paused ? act('Resume', 'resume', 'POST', 'Resumed. It is due now.', true) : null,
      h('button', { class: 'btn', type: 'button', onclick: () => { S.prefill = { event: j.name, queue: j.queue, data: pretty(j.data) }; location.hash = '#/run/' + seg(j.name); } }, 'Run again with changes'),
      J.confirm ? h('span', { class: 'confirm' }, 'Delete this job and its history?',
        h('button', { class: 'btn danger', type: 'button', disabled: J.busy, onclick: () => jobAction('', 'DELETE') }, 'Delete'),
        h('button', { class: 'btn', type: 'button', onclick: () => { J.confirm = false; render(); } }, 'Keep'))
        : h('button', { class: 'btn danger', type: 'button', onclick: () => { J.confirm = true; render(); } }, 'Delete'));

    const trace = !j.traceId ? dash()
      : S.ov && /^https?:\/\//.test(S.ov.traceUrl || '')
        ? h('a', { class: 'id', href: S.ov.traceUrl.replace('{traceId}', seg(j.traceId)), target: '_blank', rel: 'noreferrer noopener' }, j.traceId)
        : h('span', { class: 'id' }, j.traceId);
    const fact = (name, value) => [h('dt', null, name), h('dd', null, value)];
    const errors = (j.errors || []).slice().reverse();
    const logs = j.logs || [];

    return [
      h('div', { class: 'title' },
        h('div', null, crumb,
          h('h1', null, h('span', null, j.name || j.id), statusPill(j)),
          h('p', { class: 'meta' }, h('span', { class: 'id' }, j.id))),
        actions),
      J.said ? h('p', { class: 'said' + (J.said.neg ? ' neg' : ''), role: 'status' }, J.said.text) : null,
      h('div', { class: 'grid' },
        h('div', { class: 'stack' },
          h('section', { class: 'card' }, h('header', null, h('h2', null, 'Payload')), h('pre', null, pretty(j.data))),
          h('section', { class: 'card' },
            h('header', null, h('h2', null, 'Errors'), h('span', { class: 'note' }, errors.length > 1 ? count(errors.length) + ', newest first' : j.execId ? 'Of this execution' : null)),
            errors.length ? errors.map((e) => h('div', { class: 'attempt' },
              h('div', { class: 'line' }, h('p', null, e.message), e.timestamp ? stamp(e.timestamp) : null),
              e.stack ? h('details', null, h('summary', null, 'Stack'), h('pre', null, e.stack)) : null))
              : h('p', { class: 'empty' }, 'No attempt of this job has failed.')),
          h('section', { class: 'card' },
            h('header', null, h('h2', null, 'Logs'), h('span', { class: 'note' }, logs.length ? plural(logs.length, 'line') : null)),
            logs.length ? h('ol', { class: 'logs' }, logs.map((l) => h('li', null, l.timestamp ? stamp(l.timestamp) : null, h('span', null, l.message))))
              : h('p', { class: 'empty' }, 'The handler has logged nothing. c.Log writes here.'))),
        h('div', { class: 'stack' },
          h('section', { class: 'card' }, h('header', null, h('h2', null, 'Record')),
            h('dl', { class: 'facts' },
              fact('Queue', h('a', { href: jobsHref(j.queue, '') }, j.queue)),
              // retryCount is what is left of the budget, not the budget: hound counts it down.
              fact('Retries', [h('span', { class: 'num' }, j.retriedAttempts), h('span', { class: 'muted' }, ' used, '), h('span', { class: 'num' }, j.retryCount), h('span', { class: 'muted' }, ' left')]),
              fact('Retry delay', j.retryCount + j.retriedAttempts ? millis(j.retryDelayMs || 1000) + (j.retryBackoff === 'exponential' ? ', doubling' : ', fixed') : dash()),
              fact('Priority', figure(j.priority)),
              over(j) ? fact('Finished', stamp(j.lastRun || j.timestamp))
                : [fact('Added', stamp(j.timestamp)), fact('Due', j.paused || j.delayUntil >= NEVER ? 'When resumed' : stamp(j.delayUntil))],
              j.repeatCount ? fact('Cron runs', figure(j.repeatCount)) : null,
              j.execId ? fact('Execution', h('span', { class: 'id' }, j.execId)) : null,
              fact('Trace', trace))))),
    ];
  }
  function pretty(data) {
    if (data === undefined) return '{}';
    try { return JSON.stringify(data, null, 2); } catch { return String(data); }
  }
  async function jobAction(verb, method, said) {
    const J = S.job, r = S.route;
    J.busy = true; J.said = null; render();
    try {
      await api(jobPath(r.queue, r.id) + (verb ? '/' + verb : ''), { method });
      if (method === 'DELETE') {
        J.rec = null; J.gone = true; J.confirm = false;
        J.said = { text: 'Deleted.' };
      } else J.said = { text: said };
    } catch (err) {
      J.said = { neg: true, text: err.message };
    }
    // Retry emits without waiting for the write, as Emit does: give it a
    // moment, or the record read back is still the failed one.
    if (verb === 'retry') await new Promise((done) => setTimeout(done, 400));
    J.busy = false;
    if (!J.gone) await loadJob(); else render();
    loadOverview();
  }

  // ── Run a job ───────────────────────────────────────────────────────────

  const UNITS = { seconds: 1000, minutes: 60000, hours: 3600000 };

  function startRun() {
    const jobs = (S.ov && S.ov.jobs) || [];
    const p = S.prefill || {};
    S.prefill = null;
    const event = p.event || S.route.event || (jobs[0] && jobs[0].event) || '';
    const known = jobs.some((j) => j.event === event);
    S.run = {
      event: known ? event : '', other: known ? '' : event, queue: known ? '' : p.queue || '',
      data: p.data || '{}', delay: '', unit: 'seconds', attempts: '', retryDelay: '', backoff: 'fixed', priority: '', id: '',
      busy: false, result: null, err: null,
    };
  }
  // request is the body the form would send, or why it cannot be sent. The
  // payload goes in as the text that was typed: parsing it here and writing
  // it out again would round an integer past 2^53, and change the job's id.
  function runRequest() {
    const R = S.run;
    const event = R.event || R.other.trim();
    if (!event) return { err: 'Choose a job.' };
    const data = R.data.trim() || '{}';
    try { JSON.parse(data); } catch (e) { return { err: 'The payload is not JSON: ' + e.message }; }
    const options = {};
    const whole = (name, value, key, min) => {
      if (value === '') return null;
      const n = Number(value);
      if (!Number.isInteger(n) || n < min) return name + ' must be a whole number' + (min === 0 ? ', zero or more.' : '.');
      options[key] = n;
      return null;
    };
    const bad = whole('Retries', R.attempts, 'attempts', 0) || whole('Retry delay', R.retryDelay, 'retryDelayMs', 0)
      || whole('Priority', R.priority, 'priority', -1e9);
    if (bad) return { err: bad };
    if (R.delay !== '') {
      const n = Number(R.delay);
      if (!(n >= 0)) return { err: 'The delay must be zero or more.' };
      if (n > 0) options.delay = Date.now() + Math.round(n * UNITS[R.unit]);
    }
    if (options.attempts && R.backoff === 'exponential') options.retryBackoff = 'exponential';
    if (R.id.trim()) options.id = R.id.trim();
    if (!R.event && R.queue.trim()) options.queue = R.queue.trim();
    const has = Object.keys(options).length > 0;
    return {
      event, options,
      raw: '{"event":' + JSON.stringify(event) + ',"data":' + data + (has ? ',"options":' + JSON.stringify(options) : '') + '}',
      shown: '{\n  "event": ' + JSON.stringify(event) + ',\n  "data": ' + data.split('\n').join('\n  ')
        + (has ? ',\n  "options": ' + JSON.stringify(options) : '') + '\n}',
    };
  }

  function viewRun() {
    // The form is built from the registered jobs, so it waits for them.
    if (!S.ov) {
      return [h('div', { class: 'title' }, h('div', null, h('h1', null, h('span', null, 'Run a job')))),
        S.ovErr ? failure('the registered jobs', S.ovErr, loadOverview) : h('p', { class: 'muted' }, 'Loading\u2026')];
    }
    if (!S.run) startRun();
    const R = S.run, ov = S.ov, jobs = ov.jobs;
    if (ov && ov.readOnly) {
      return [h('div', { class: 'title' }, h('div', null, h('h1', null, h('span', null, 'Run a job')))),
        h('p', { class: 'empty' }, 'This dashboard is read-only. Jobs are run from the application.')];
    }
    const preview = h('pre', { 'aria-live': 'polite' });
    const problem = h('small', { class: 'neg', role: 'alert' });
    const submit = h('button', { class: 'btn primary', type: 'submit' }, 'Queue the job');
    const about = h('dl', { class: 'facts' });
    const other = h('div', { class: 'row2' });

    // Typing repaints the preview and nothing else: a form that rebuilt
    // itself on every key would drop the caret.
    const sync = () => {
      const req = runRequest();
      preview.textContent = req.err ? '' : 'POST api/emit\n\n' + req.shown;
      problem.textContent = req.err || '';
      problem.hidden = !req.err;
      submit.disabled = !!req.err || R.busy;
      other.hidden = !!R.event;
      const j = jobs.find((x) => x.event === R.event);
      about.replaceChildren(...[
        h('dt', null, 'Queue'), h('dd', null, j ? j.queue : R.queue.trim() || 'default'),
        h('dt', null, 'Handler'), h('dd', null, j ? 'Registered in this process' : 'Not in this process: a worker elsewhere has to run it'),
        j && j.cron ? [h('dt', null, 'Schedule'), h('dd', null, h('code', null, j.cron))] : null,
        j && j.concurrency ? [h('dt', null, 'At once'), h('dd', { class: 'num' }, j.concurrency)] : null,
        h('dt', null, 'Job id'), h('dd', null, R.id.trim() ? h('span', { class: 'id' }, R.id.trim()) : 'From the job and the payload: the same payload is the same job'),
      ].flat(Infinity).filter(Boolean));
    };
    const bind = (key) => ({ value: R[key], oninput: (e) => { R[key] = e.target.value; sync(); } });
    const field = (label, control, hint) => h('label', { class: 'field' }, h('span', null, label), control, hint ? h('small', null, hint) : null);

    const form = h('form', { class: 'card', novalidate: true, onsubmit: (e) => { e.preventDefault(); sendRun(); } },
      field('Job', h('span', { class: 'select' }, h('select', { value: R.event, onchange: (e) => { R.event = e.target.value; sync(); } },
        jobs.map((j) => h('option', { value: j.event }, j.event + '  ·  ' + j.queue)),
        h('option', { value: '' }, 'Another event…')))),
      fill(other, [field('Event', h('input', { type: 'text', autocomplete: 'off', spellcheck: 'false', ...bind('other') })),
        field('Queue', h('input', { type: 'text', autocomplete: 'off', spellcheck: 'false', placeholder: 'default', ...bind('queue') }))]),
      field('Payload', h('textarea', { class: 'code', spellcheck: 'false', autocapitalize: 'off', rows: 10, ...bind('data') }), 'JSON, handed to the handler as its data.'),
      h('div', { class: 'row3' },
        field('Delay', h('input', { type: 'number', min: 0, inputmode: 'decimal', placeholder: '0', ...bind('delay') })),
        field('Unit', h('span', { class: 'select' }, h('select', { value: R.unit, onchange: (e) => { R.unit = e.target.value; sync(); } },
          Object.keys(UNITS).map((u) => h('option', { value: u }, u))))),
        field('Priority', h('input', { type: 'number', inputmode: 'numeric', placeholder: '0', ...bind('priority') }))),
      h('div', { class: 'row3' },
        field('Retries', h('input', { type: 'number', min: 0, inputmode: 'numeric', placeholder: '0', ...bind('attempts') })),
        field('Retry delay, ms', h('input', { type: 'number', min: 0, inputmode: 'numeric', placeholder: '1000', ...bind('retryDelay') })),
        field('Backoff', h('span', { class: 'select' }, h('select', { value: R.backoff, onchange: (e) => { R.backoff = e.target.value; sync(); } },
          h('option', { value: 'fixed' }, 'Fixed'), h('option', { value: 'exponential' }, 'Exponential'))))),
      field('Job id', h('input', { type: 'text', autocomplete: 'off', spellcheck: 'false', placeholder: 'Derived from the payload', ...bind('id') })),
      h('div', { class: 'actions' }, problem, submit));

    sync();
    return [
      h('div', { class: 'title' }, h('div', null,
        h('span', { class: 'crumb' }, h('a', { href: '#/' }, 'Overview'), ' / Run'),
        h('h1', null, h('span', null, 'Run a job')))),
      R.result ? h('p', { class: 'said', role: 'status' }, 'Queued as ', h('a', { class: 'id', href: jobHref(R.result.queue, R.result.jobId) }, R.result.jobId), ' on ', R.result.queue, '.') : null,
      R.err ? h('p', { class: 'said neg', role: 'alert' }, R.err) : null,
      h('div', { class: 'grid' }, form,
        h('div', { class: 'stack' },
          h('section', { class: 'card' }, h('header', null, h('h2', null, 'Where it goes')), about),
          h('section', { class: 'card' }, h('header', null, h('h2', null, 'Request')), preview))),
    ];
  }
  async function sendRun() {
    const R = S.run, req = runRequest();
    if (req.err || R.busy) return;
    R.busy = true; R.err = null; R.result = null;
    try {
      const res = await api('api/emit', { method: 'POST', raw: req.raw });
      const known = ((S.ov && S.ov.jobs) || []).find((j) => j.event === req.event);
      R.result = { jobId: res.jobId, queue: req.options.queue || (known ? known.queue : 'default') };
    } catch (err) {
      R.err = err.message;
    }
    R.busy = false;
    render();
    loadOverview();
  }

  // ── Routing and the clock ───────────────────────────────────────────────

  function navigate() {
    const r = S.route = parseRoute();
    if (r.view === 'jobs') {
      const key = r.queue + '\n' + r.status;
      if (S.list.key !== key) S.list = { key, rows: [], more: false, loading: false, loaded: false, err: null };
      loadList(false);
    } else if (r.view === 'job') {
      const key = r.queue + '\n' + r.id;
      if (S.job.key !== key) S.job = { key, rec: null, loading: false, err: null, gone: false, busy: false, said: null, confirm: false };
      loadJob();
    } else if (r.view === 'run') {
      S.run = null;
    }
    chrome();
    render();
    view.focus({ preventScroll: true });
    window.scrollTo(0, 0);
  }

  function tick() {
    if (document.hidden) return;
    loadOverview();
    if (S.route.view === 'jobs') loadList(false);
  }

  const theme = document.getElementById('theme');
  const stored = (() => { try { return localStorage.getItem('hound-theme'); } catch { return null; } })();
  if (stored === 'light' || stored === 'dark') document.documentElement.dataset.theme = stored;
  theme.addEventListener('click', () => {
    const now = document.documentElement.dataset.theme || (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark');
    const next = now === 'light' ? 'dark' : 'light';
    document.documentElement.dataset.theme = next;
    try { localStorage.setItem('hound-theme', next); } catch { /* private mode: the choice lasts the page */ }
  });

  addEventListener('hashchange', navigate);
  addEventListener('resize', drawStrip);
  document.addEventListener('visibilitychange', () => { if (!document.hidden) tick(); });
  setInterval(tick, POLL);

  navigate();
  loadOverview();
  listen();
})();
