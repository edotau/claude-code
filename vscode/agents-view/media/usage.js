'use strict';
(function () {
  const vscode = acquireVsCodeApi();
  const U = window.UsageModel;
  const root = document.getElementById('root');
  const saved = vscode.getState() || {};
  const state = { open: saved.open || {}, closed: saved.closed || {} };
  let model = null;
  let show = 'used';
  let error = '';
  let busy = false;
  let at = 0;
  const FULL = 100;
  const MIN_BAR = 4;
  const TICK_MS = 1e3;

  const save = () => vscode.setState(state);

  function el(tag, cls, text, attrs) {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    if (attrs) for (const k of Object.keys(attrs)) n.setAttribute(k, attrs[k]);
    return n;
  }

  function onKey(e, head, toggle) {
    if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggle(); return; }
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    const all = Array.from(root.querySelectorAll('[data-key]'));
    const i = all.indexOf(head) + (e.key === 'ArrowDown' ? 1 : -1);
    if (all[i]) { e.preventDefault(); all[i].focus(); }
  }

  function clickable(head, key, toggle) {
    head.setAttribute('tabindex', '0');
    head.dataset.key = key;
    head.addEventListener('click', toggle);
    head.addEventListener('keydown', (e) => onKey(e, head, toggle));
  }

  function countdown(q) {
    if (!q.resetsAt) return el('span', null, q.resets ? 'resets ' + q.resets : '');
    const n = el('span', 'countdown', 'resets in ' + U.formatCountdown(q.resetsAt, Date.now()), { title: q.resets });
    n.dataset.reset = String(q.resetsAt);
    return n;
  }

  function quotaCard(q) {
    const card = el('div', 'card');
    const head = el('div', 'uhead');
    head.append(el('span', 'desc', q.title || '(provider)'));
    if (q.state) head.append(el('span', 'badge state ' + q.state, q.state));
    const meta = el('div', 'meta');
    if (q.sub) meta.append(el('span', null, q.sub));
    const pct = show === 'left' ? Math.max(0, FULL - q.used) : q.used;
    meta.append(el('span', null, pct + '% ' + (show === 'left' ? 'left' : 'used')));
    if (q.credits) meta.append(el('span', null, q.credits));
    meta.append(countdown(q));
    const track = el('div', 'bar', null, { role: 'meter', 'aria-valuenow': String(q.used), 'aria-valuemin': '0', 'aria-valuemax': String(FULL) });
    const fill = el('div', 'bar-fill ' + q.state);
    fill.style.width = q.used + '%';
    track.append(fill);
    head.append(meta, track);
    if (q.note) head.append(el('div', 'meta', q.note));
    card.append(head);
    return card;
  }

  function spark(a) {
    const row = el('div', 'spark', null, { 'aria-label': 'Daily tokens' });
    for (const d of a.daily) {
      const b = el('span', null, null, { title: d.date + ': ' + U.fmtTok(d.tokens) + ' tokens, ' + d.turns + ' turns' });
      b.style.height = (a.dailyMax ? Math.max(MIN_BAR, Math.round((d.tokens / a.dailyMax) * FULL)) : MIN_BAR) + '%';
      row.append(b);
    }
    return row;
  }

  function rows(list, cols, header) {
    const t = el('div', 'rows cols' + cols.length);
    for (const [i, h] of (header || []).entries()) t.append(el('span', 'label ' + (i ? 'num' : 'name'), h));
    for (const r of list) for (const [i, c] of cols.entries()) t.append(el('span', i ? 'num' : 'name', c(r)));
    return t;
  }

  function card(key, headFn, bodyFn) {
    const wrap = el('div', 'card');
    const open = !!state.open[key];
    const head = el('div', 'card-head uhead', null, { role: 'button', 'aria-expanded': String(open) });
    head.append(el('span', 'chev', open ? '▾' : '▸'));
    headFn(head);
    clickable(head, key, () => { if (open) delete state.open[key]; else state.open[key] = true; save(); render(); });
    wrap.append(head);
    if (open) { const body = el('div', 'detail'); bodyFn(body); wrap.append(body); }
    return wrap;
  }

  function agentCard(a) {
    return card(a.key, (h) => {
      h.append(el('span', 'desc', a.agent), el('span', 'count', U.fmtTok(a.tokens)));
      const meta = el('div', 'meta');
      meta.append(el('span', null, a.turns + ' turns'), el('span', null, a.sessions + ' sessions'));
      if (a.activeDays) meta.append(el('span', null, a.activeDays + ' active days'));
      if (a.note) meta.append(el('span', null, a.note));
      h.append(meta);
    }, (b) => {
      if (!a.models.length && !a.daily.length) b.append(el('div', 'muted', 'No usage in window.'));
      if (a.models.length) b.append(el('div', 'label', 'Models'), rows(a.models, [(m) => m.label, (m) => U.fmtTok(m.tokens), (m) => m.turns + ' turns']));
      if (a.daily.length) b.append(el('div', 'label', 'Daily tokens'), spark(a));
    });
  }

  function apiCard(g) {
    return card(g.key, (h) => {
      h.append(el('span', 'desc', g.title), el('span', 'count', U.fmtTok(g.last30d) + ' / 30d'));
    }, (b) => {
      const cols = [(r) => r.model, (r) => U.fmtTok(r.today), (r) => U.fmtTok(r.last30d), (r) => U.fmtTok(r.allTime)];
      b.append(rows(g.rows, cols, ['Model', 'Today', '30 days', 'All time']));
    });
  }

  function section(key, title, count, items) {
    const sec = el('section', 'session');
    const closed = !!state.closed[key];
    const head = el('div', 'sess-head', null, { role: 'button', 'aria-expanded': String(!closed) });
    head.append(el('span', 'chev', closed ? '▸' : '▾'), el('span', 'sess-title', title), el('span', 'count', String(count)));
    clickable(head, key, () => { if (closed) delete state.closed[key]; else state.closed[key] = true; save(); render(); });
    sec.append(head);
    if (closed) return sec;
    const body = el('div', 'sess-body');
    if (!items.length) body.append(el('div', 'muted pad', 'None.'));
    for (const n of items) body.append(n);
    sec.append(body);
    return sec;
  }

  function toolbar() {
    const bar = el('div', 'toolbar');
    bar.append(el('span', 'muted', busy ? 'Refreshing...' : at ? 'Updated ' + new Date(at).toLocaleTimeString() : ''));
    const b = el('button', 'icon', '↻', { title: 'Refresh usage', 'aria-label': 'Refresh usage', type: 'button' });
    b.disabled = busy;
    b.addEventListener('click', () => vscode.postMessage({ type: 'refresh' }));
    bar.append(b);
    return bar;
  }

  function footer(f) {
    const n = el('div', 'meta pad');
    n.append(el('span', null, 'Window: ' + f.windowDays + (f.windowDays === 1 ? ' day' : ' days')));
    n.append(el('span', null, 'Peak input: ' + U.fmtTok(f.peak) + ' tok/min'));
    if (f.billing) n.append(el('span', null, 'Billing: ' + f.billing));
    return n;
  }

  function render() {
    const focusKey = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : null;
    const top = window.scrollY;
    root.textContent = '';
    root.append(toolbar(), el('div', error ? 'err pad' : 'hidden', error));
    if (!model) { root.append(el('div', 'muted pad', busy ? 'Loading usage...' : 'No usage data.')); return; }
    root.append(section('quotas', 'Plan quotas', model.quotas.length, model.quotas.map(quotaCard)));
    root.append(section('agents', 'Agents', model.agents.length, model.agents.map(agentCard)));
    root.append(section('api', 'API keys (tokens)', model.api.length, model.api.map(apiCard)));
    root.append(footer(model.footer));
    if (focusKey) {
      const n = Array.from(root.querySelectorAll('[data-key]')).find((x) => x.dataset.key === focusKey);
      if (n) n.focus({ preventScroll: true });
    }
    window.scrollTo(0, top);
  }

  window.addEventListener('message', (e) => {
    const m = e.data;
    if (m.type === 'busy') { busy = !!m.busy; render(); return; }
    if (m.type !== 'usage') return;
    if (m.model) model = m.model;
    if (m.show === 'left' || m.show === 'used') show = m.show;
    if (m.at) at = m.at;
    error = m.error || '';
    render();
  });

  setInterval(() => {
    for (const n of root.querySelectorAll('.countdown[data-reset]')) {
      n.textContent = 'resets in ' + U.formatCountdown(Number(n.dataset.reset), Date.now());
    }
  }, TICK_MS);

  render();
  vscode.postMessage({ type: 'ready' });
})();
