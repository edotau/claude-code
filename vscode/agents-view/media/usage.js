'use strict';
(function () {
  const shared = window.AgentsShared;
  const vscode = shared ? shared.vscode : acquireVsCodeApi();
  const U = window.UsageModel;
  const root = document.getElementById('usage-root') || document.getElementById('root');
  let model = null;
  let show = 'used';
  let error = '';
  let busy = false;
  let at = 0;
  const FULL = 100;
  const TICK_MS = 1e3;


  function el(tag, cls, text, attrs) {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    if (attrs) for (const k of Object.keys(attrs)) n.setAttribute(k, attrs[k]);
    return n;
  }

  const NS = 'http://www.w3.org/2000/svg';
  function svg(paths, stroke, fill) {
    const s = document.createElementNS(NS, 'svg');
    s.setAttribute('viewBox', '0 0 24 24');
    for (const d of paths) {
      const p = document.createElementNS(NS, 'path');
      p.setAttribute('d', d);
      p.setAttribute('fill', fill || 'none');
      if (stroke) { p.setAttribute('stroke', stroke); p.setAttribute('stroke-width', '2.1'); p.setAttribute('stroke-linejoin', 'round'); p.setAttribute('stroke-linecap', 'round'); }
      s.append(p);
    }
    return s;
  }
  function providerBadge(label, isKeySection) {
    const low = String(label || '').toLowerCase();
    const wrap = el('span', 'p-ico');
    if (low.includes('databricks') || low.includes('ai-gateway') || low.includes('gw-') || low.includes('dbx')) {
      wrap.append(svg(['M12 3l9 4.5-9 4.5-9-4.5z', 'M3 12l9 4.5 9-4.5', 'M3 16.5L12 21l9-4.5'], '#FF3621'));
    } else if (low.includes('google') || low.includes('gemini') || low.includes('agy')) {
      wrap.append(svg(['M12 2C12.7 7.4 16.6 11.3 22 12C16.6 12.7 12.7 16.6 12 22C11.3 16.6 7.4 12.7 2 12C7.4 11.3 11.3 7.4 12 2Z'], null, '#4285F4'));
    } else if (low.includes('anthropic') || low.includes('claude')) {
      wrap.append(svg(['M12 3v18M4.2 7.5l15.6 9M19.8 7.5l-15.6 9'], '#D97757'));
    } else if (low.includes('openai') || low.includes('codex') || low.includes('chatgpt') || low.includes('gpt')) {
      wrap.append(svg(['M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18zm0 4.5a4.5 4.5 0 1 1 0 9 4.5 4.5 0 0 1 0-9z'], '#10A37F'));
    } else if (low.includes('magnitude') || low.includes('local') || low.includes('qwen')) {
      wrap.append(svg(['M7 7h10v10H7z', 'M9 3v4M15 3v4M9 17v4M15 17v4M3 9h4M3 15h4M17 9h4M17 15h4'], '#22C55E'));
    }
    if (isKeySection && (low.includes('api') || low.includes('key')) && !low.includes('ai-gateway')) {
      wrap.append(svg(['M15 7a4 4 0 1 0-3.4 3.9L5 17.5V20h3v-2h2v-2h1.6A4 4 0 0 0 15 7z'], '#EAB308'));
    }
    return wrap.childNodes.length ? wrap : null;
  }
  function namedCell(cls, text, isKeySection, attrs) {
    const cell = el('span', cls, null, attrs);
    const ico = providerBadge(text, isKeySection);
    if (ico) cell.append(ico);
    cell.append(document.createTextNode(String(text || '')));
    return cell;
  }

  function countdown(q) {
    if (!q.resetsAt) return el('span', null, q.resets ? 'resets ' + q.resets : '');
    const n = el('span', 'countdown', 'resets in ' + U.formatCountdown(q.resetsAt, Date.now()), { title: q.resets });
    n.dataset.reset = String(q.resetsAt);
    return n;
  }

  // Flat layout: section labels and grid rows only, so quotas, agents and API keys all fit in one panel.
  function heading(title, count) {
    const h = el('div', 'u-sec');
    h.append(el('span', null, title), el('span', 'count', String(count)));
    return h;
  }

  function quotaRow(q) {
    const r = el('div', 'q-row');
    const pct = show === 'left' ? Math.max(0, FULL - q.used) : q.used;
    r.append(namedCell('name', q.title || '(provider)', false, { title: [q.sub, q.credits, q.note].filter(Boolean).join(' · ') }));
    r.append(el('span', 'num tone-' + (q.state || 'ok'), pct + '% ' + (show === 'left' ? 'left' : 'used')));
    r.append(countdown(q));
    const track = el('div', 'bar', null, { role: 'meter', 'aria-valuenow': String(q.used), 'aria-valuemin': '0', 'aria-valuemax': String(FULL) });
    const fill = el('div', 'bar-fill ' + q.state);
    fill.style.width = q.used + '%';
    track.append(fill);
    r.append(track);
    return r;
  }

  // Magnitude, one series: horizontal bars sorted by size, one hue, value at the bar end, tooltip per bar.
  function agentBars(list) {
    const sorted = [...list].sort((a, b) => b.tokens - a.tokens);
    const max = sorted.length ? sorted[0].tokens : 0;
    const chart = el('div', 'hbars', null, { role: 'img', 'aria-label': 'Tokens by agent' });
    for (const a of sorted) {
      const track = el('span', 'hbar-track', null, { title: a.agent + ': ' + U.fmtTok(a.tokens) + ' tokens, ' + a.turns + ' turns' });
      const fill = el('span', 'hbar-fill');
      fill.style.width = (max ? Math.max(0.5, (a.tokens / max) * FULL) : 0) + '%';
      track.append(fill);
      chart.append(el('span', 'name', a.agent), track, el('span', 'num', U.fmtTok(a.tokens)));
    }
    return chart;
  }

  // Change over time: daily tokens summed per date over the agents that report a daily series.
  function dailyColumns(list) {
    const byDate = new Map();
    for (const a of list) for (const d of a.daily) {
      const cur = byDate.get(d.date) || { tokens: 0, turns: 0 };
      byDate.set(d.date, { tokens: cur.tokens + d.tokens, turns: cur.turns + d.turns });
    }
    const days = [...byDate.entries()].sort(([x], [y]) => (x < y ? -1 : 1));
    const max = Math.max(0, ...days.map(([, v]) => v.tokens));
    const wrap = el('div', 'cols-chart');
    const plot = el('div', 'cols-plot', null, { role: 'img', 'aria-label': 'Daily tokens, all agents' });
    for (const [date, v] of days) {
      const hit = el('span', 'col-hit', null, { title: date + ': ' + U.fmtTok(v.tokens) + ' tokens, ' + v.turns + ' turns' });
      const bar = el('span', 'col-bar');
      bar.style.height = (max ? Math.max(1, (v.tokens / max) * FULL) : 0) + '%';
      hit.append(bar);
      plot.append(hit);
    }
    const axis = el('div', 'cols-axis muted');
    if (days.length) axis.append(el('span', null, days[0][0]), el('span', null, 'peak ' + U.fmtTok(max)), el('span', null, days[days.length - 1][0]));
    wrap.append(plot, axis);
    return days.length ? wrap : el('div', 'muted pad', 'No daily data.');
  }

  function header(t, labels) {
    for (const [i, h] of labels.entries()) t.append(el('span', 'label ' + (i ? 'num' : 'name'), h));
  }

  // Totals only, one row per agent; the per-model breakdown is modelRows.
  function agentRows(list) {
    const t = el('div', 'rows cols4');
    header(t, ['Agent', 'Tokens', 'Turns', 'Sessions']);
    for (const a of list) {
      const days = a.activeDays ? a.activeDays + ' active days' : '';
      t.append(el('span', 'name strong', a.agent, { title: [days, a.note].filter(Boolean).join(' · ') }), el('span', 'num', U.fmtTok(a.tokens)), el('span', 'num', a.turns), el('span', 'num', a.sessions));
    }
    return t;
  }

  function modelRows(list) {
    const t = el('div', 'rows cols3');
    header(t, ['Model', 'Tokens', 'Turns']);
    for (const a of list) {
      t.append(el('span', 'name strong', a.agent), el('span', 'num', U.fmtTok(a.tokens)), el('span', 'num', a.turns));
      for (const m of a.models) t.append(el('span', 'name sub', m.label), el('span', 'num muted', U.fmtTok(m.tokens)), el('span', 'num muted', m.turns));
    }
    return t;
  }

  // A key with one row puts that row (its spend) beside the key's name; more rows nest under it.
  function apiRows(list) {
    const t = el('div', 'rows cols5');
    header(t, ['Provider', 'Spend', 'Today', '30d', 'All']);
    const nums = (r) => [el('span', 'num', U.fmtTok(r.today)), el('span', 'num', U.fmtTok(r.last30d)), el('span', 'num muted', U.fmtTok(r.allTime))];
    for (const g of list) {
      if (g.rows.length === 1) { t.append(namedCell('name strong', g.title, true), el('span', 'num muted', g.rows[0].model), ...nums(g.rows[0])); continue; }
      t.append(namedCell('span strong', g.title, true));
      for (const r of g.rows) t.append(el('span', 'name sub', r.model), el('span', 'num'), ...nums(r));
    }
    return t;
  }

  function toolbar() {
    const bar = el('div', 'toolbar');
    bar.append(el('span', 'muted', busy ? 'Refreshing...' : at ? 'Updated ' + new Date(at).toLocaleTimeString() : ''));
    const b = el('button', 'icon', '↻', { title: 'Refresh usage', 'aria-label': 'Refresh usage', type: 'button' });
    b.disabled = busy;
    b.addEventListener('click', () => vscode.postMessage({ type: 'usage-refresh' }));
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
    const top = window.scrollY;
    root.textContent = '';
    root.append(toolbar(), el('div', error ? 'err pad' : 'hidden', error));
    if (!model) { root.append(el('div', 'muted pad', busy ? 'Loading usage...' : 'No usage data.')); return; }
    // Two columns when the pane is wide (Models | quotas, API keys, agent totals); one column when narrow.
    const grid = el('div', 'u-grid');
    const left = el('div', 'u-col');
    const right = el('div', 'u-col');
    const withModels = model.agents.filter((a) => a.models.length);
    const modelCount = withModels.reduce((n, a) => n + a.models.length, 0);
    if (withModels.length) left.append(heading('Models', modelCount), modelRows(withModels));
    if (model.agents.length) right.append(heading('Daily tokens', model.agents.filter((a) => a.daily.length).map((a) => a.agent).join(', ') || 'none'), dailyColumns(model.agents), heading('Tokens by agent', model.agents.length), agentBars(model.agents));
    if (model.quotas.length) right.append(heading('Plan quotas', model.quotas.length), ...model.quotas.map(quotaRow));
    if (model.api.length) right.append(heading('API keys (tokens)', model.api.length), apiRows(model.api));
    if (model.agents.length) right.append(heading('Agents', model.agents.length), agentRows(model.agents));
    for (const col of [left, right]) if (col.childNodes.length) grid.append(col);
    root.append(grid);
    root.append(footer(model.footer));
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
  vscode.postMessage({ type: 'usage-ready' });
})();
