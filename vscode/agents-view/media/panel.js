'use strict';
(function () {
  const shared = window.AgentsShared;
  const vscode = shared.vscode;
  const root = document.getElementById('root');
  const saved = shared.getState('tasks') || {};
  const state = { open: saved.open || {}, closed: saved.closed || {}, steps: saved.steps || {}, older: !!saved.older };
  let model = { sessions: [] };
  let error = '';
  const details = new Map();
  let first = true;

  const save = () => shared.setState('tasks', state);

  function el(tag, cls, text, attrs) {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    if (attrs) for (const k of Object.keys(attrs)) n.setAttribute(k, attrs[k]);
    return n;
  }

  function elapsed(start, end) {
    if (!start) return '';
    const s = Math.max(0, Math.floor(((end || Date.now()) - start) / 1000));
    if (s < 60) return s + 's';
    if (s < 3600) return Math.floor(s / 60) + 'm ' + (s % 60) + 's';
    return Math.floor(s / 3600) + 'h ' + Math.floor((s % 3600) / 60) + 'm';
  }

  const fmtTok = (n) => (n >= 1e6 ? (n / 1e6).toFixed(1) + 'M' : n >= 1e3 ? (n / 1e3).toFixed(1) + 'k' : String(n));

  function button(label, title, fn) {
    const b = el('button', 'icon', label, { title, 'aria-label': title, type: 'button' });
    b.addEventListener('click', (e) => { e.stopPropagation(); fn(); });
    return b;
  }

  function pre(text, cls) {
    return el('pre', 'block ' + (cls || ''), text);
  }

  function collapsible(head, body, cls, key) {
    const wrap = el('div', 'step ' + (cls || ''));
    const h = el('div', 'step-head', null, { tabindex: '0', role: 'button', 'aria-expanded': 'false' });
    h.appendChild(head);
    body.hidden = !(key && state.steps[key]);
    h.setAttribute('aria-expanded', String(!body.hidden));
    const flip = () => {
      body.hidden = !body.hidden;
      h.setAttribute('aria-expanded', String(!body.hidden));
      if (key) { if (body.hidden) delete state.steps[key]; else state.steps[key] = true; save(); }
    };
    h.addEventListener('click', flip);
    h.addEventListener('keydown', (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); e.stopPropagation(); flip(); } });
    wrap.append(h, body);
    return wrap;
  }

  function stepRow(s) {
    const head = el('span', 'step-line');
    head.append(el('span', 'tool', s.kind === 'tool' ? s.tool || 'tool' : s.kind));
    if (s.arg) head.append(el('span', 'arg', s.arg));
    const body = pre(s.text || '(no content)');
    return collapsible(head, body, s.error ? 'error' : '', s.key);
  }

  function subagentDetail(box, d) {
    if (!d.steps || !d.steps.length) box.append(el('div', 'muted', 'No steps recorded.'));
    for (const s of d.steps || []) box.append(stepRow(s));
    if (!d.result) return;
    box.append(el('div', 'label', 'Result'), pre(d.result, 'result'));
  }

  function textDetail(box, t, d) {
    const labeled = [['Command', t.command], ['Task', t.task]].filter((x) => x[1]);
    for (const [l, v] of labeled) box.append(el('div', 'label', l), pre(v));
    if (t.error) box.append(el('div', 'label', t.errorKind ? 'Error (' + t.errorKind + ')' : 'Error'), pre(t.error, 'err'));
    const routeMeta = [t.route, t.runner, t.effort ? 'effort=' + t.effort : ''].filter(Boolean).join(' · ');
    if (routeMeta) box.append(el('div', 'muted', 'Route: ' + routeMeta));
    if (t.kind === 'dispatch') box.append(el('div', 'muted', 'Usage: ' + fmtTok(t.tokens.in) + ' in / ' + fmtTok(t.tokens.out) + ' out'));
    box.append(el('div', 'label', t.kind === 'shell' ? 'Output (last 40 lines)' : 'Log (tail)'), pre(d.text || '(empty)'));
  }

  function detailBody(t, d) {
    const box = el('div', 'detail');
    if (!d) box.append(el('div', 'muted', 'Loading...'));
    else if (d.error) box.append(el('div', 'err', d.error));
    else if (t.kind === 'subagent' || t.kind === 'workflow') subagentDetail(box, d);
    else textDetail(box, t, d);
    return box;
  }

  function actions(t) {
    const bar = el('span', 'actions');
    if (t.transcript || t.log || t.output) bar.append(button('↗', 'Open ' + (t.transcript ? 'transcript' : t.log ? 'log' : 'output'), () => vscode.postMessage({ type: 'open', id: t.id })));
    if (t.kind === 'dispatch') {
      bar.append(button('▶', 'Show result', () => vscode.postMessage({ type: 'result', id: t.id })));
      if (t.status === 'running') bar.append(button('✕', 'Cancel dispatch', () => vscode.postMessage({ type: 'cancel', id: t.id })));
    }
    return bar;
  }

  function toggleCard(t, card) {
    const open = !state.open[t.id];
    if (open) state.open[t.id] = true; else delete state.open[t.id];
    save();
    renderCard(t, card);
    vscode.postMessage({ type: 'toggle', id: t.id, open });
  }

  function renderCard(t, card) {
    card.textContent = '';
    const open = !!state.open[t.id];
    const head = el('div', 'card-head', null, { tabindex: '0', role: 'treeitem', 'aria-expanded': String(open), 'data-key': t.id });
    head.append(el('span', 'dot ' + t.status, null, { title: t.status }), el('span', 'badge', t.kind));
    head.append(el('span', 'desc', t.description));
    const meta = [t.agent, t.model].filter(Boolean).join(' · ');
    const sub = el('div', 'meta');
    if (meta) {
      const tag = String(t.route || t.model || '');
      const low = tag.toLowerCase();
      const glyph = (low.includes('databricks') || low.includes('ai-gateway') || low.includes('gw-')) ? '◆ ' :
        (low.includes('gemini-api')) ? '✦⚿ ' :
        (low.includes('google') || low.includes('gemini')) ? '✦ ' :
        (low.includes('anthropic') && low.includes('api')) ? '✳⚿ ' :
        (low.includes('anthropic') || low.includes('claude')) ? '✳ ' :
        (low.includes('magnitude') || low.includes('qwen')) ? '◈ ' : '';
      sub.append(el('span', null, glyph + meta));
    }
    const el1 = el('span', 'elapsed', elapsed(t.started, t.ended));
    if (t.status === 'running') { el1.dataset.start = String(t.started || ''); }
    sub.append(el1);
    if (t.tokens.in || t.tokens.out) sub.append(el('span', null, fmtTok(t.tokens.in) + ' in / ' + fmtTok(t.tokens.out) + ' out'));
    head.append(actions(t), sub);
    head.addEventListener('click', () => toggleCard(t, card));
    head.addEventListener('keydown', (e) => onKey(e, head, () => toggleCard(t, card)));
    card.append(head);
    if (open) card.append(detailBody(t, details.get(t.id)));
  }

  function onKey(e, head, toggle) {
    if (e.target !== head) return;
    if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggle(); return; }
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    const all = Array.from(root.querySelectorAll('.card-head, .sess-head'));
    const i = all.indexOf(head) + (e.key === 'ArrowDown' ? 1 : -1);
    if (all[i]) { e.preventDefault(); all[i].focus(); }
  }

  function renderSession(s) {
    const sec = el('section', 'session');
    const closed = !!state.closed[s.id];
    const head = el('div', 'sess-head', null, { tabindex: '0', role: 'treeitem', 'aria-expanded': String(!closed), 'data-key': 's:' + s.id });
    head.append(el('span', 'chev', closed ? '▸' : '▾'), el('span', 'sess-title', s.title));
    head.append(el('span', 'count', s.running ? s.running + ' running' : String(s.tasks.length)));
    const toggle = () => { if (closed) delete state.closed[s.id]; else state.closed[s.id] = true; save(); render(); };
    head.addEventListener('click', toggle);
    head.addEventListener('keydown', (e) => onKey(e, head, toggle));
    sec.append(head);
    if (!closed) {
      const body = el('div', 'sess-body', null, { role: 'group' });
      if (!s.tasks.length) body.append(el('div', 'muted pad', 'No tasks.'));
      for (const t of s.tasks) { const c = el('div', 'card'); renderCard(t, c); body.append(c); }
      sec.append(body);
    }
    return sec;
  }

  function render() {
    const focusKey = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : null;
    const top = window.scrollY;
    root.textContent = '';
    root.append(el('div', error ? 'err pad' : 'hidden', error));
    const shown = model.sessions.filter((s) => !s.older || state.older);
    const hidden = model.sessions.length - shown.length;
    for (const s of shown) root.append(renderSession(s));
    root.append(el('div', model.sessions.length ? 'hidden' : 'muted pad', model.sessions.length ? '' : 'No sessions.'));
    if (hidden || state.older) {
      const b = el('button', 'link', state.older ? 'Hide older sessions' : 'Show older (' + hidden + ')', { type: 'button' });
      b.addEventListener('click', () => { state.older = !state.older; save(); render(); });
      root.append(b);
    }
    if (focusKey) {
      const n = Array.from(root.querySelectorAll('[data-key]')).find((x) => x.dataset.key === focusKey);
      if (n) n.focus({ preventScroll: true });
    }
    window.scrollTo(0, top);
  }

  window.addEventListener('message', (e) => {
    const m = e.data;
    if (m.type === 'model') {
      if (m.model) model = m.model;
      error = m.error || '';
      render();
      if (first && m.model) {
        first = false;
        for (const id of Object.keys(state.open)) vscode.postMessage({ type: 'toggle', id, open: true });
      }
    } else if (m.type === 'detail') {
      details.set(m.id, m);
      const key = Array.from(root.querySelectorAll('.card-head')).find((x) => x.dataset.key === m.id);
      if (!key) return;
      for (const s of model.sessions) for (const t of s.tasks) if (t.id === m.id) renderCard(t, key.parentNode);
    }
  });

  setInterval(() => {
    for (const n of root.querySelectorAll('.elapsed[data-start]')) {
      if (n.dataset.start) n.textContent = elapsed(Number(n.dataset.start));
    }
  }, 1000);

  vscode.postMessage({ type: 'ready' });
})();
