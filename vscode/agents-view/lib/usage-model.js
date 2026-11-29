'use strict';
// Pure helpers: `claude-code usage --format json` -> Usage view model; loaded by Node and by the webview.
(function (root) {
  const num = (v) => (typeof v === 'number' && Number.isFinite(v) ? v : 0);
  const str = (v) => (v === undefined || v === null ? '' : String(v));

  const FULL = 100;

  function clampPct(v) {
    const n = Number(v);
    return Number.isFinite(n) ? Math.min(FULL, Math.max(0, n)) : 0;
  }

  function fmtTok(n) {
    const v = num(n);
    if (v >= 1e9) return (v / 1e9).toFixed(1) + 'B';
    if (v >= 1e6) return (v / 1e6).toFixed(1) + 'M';
    if (v >= 1e3) return (v / 1e3).toFixed(1) + 'k';
    return String(v);
  }

  // Remaining time as the two largest units; "now" once passed, '' without a target.
  function formatCountdown(targetMs, nowMs) {
    if (!targetMs) return '';
    const s = Math.floor((targetMs - nowMs) / 1000);
    if (s <= 0) return 'now';
    const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600), m = Math.floor((s % 3600) / 60);
    if (d) return d + 'd ' + h + 'h';
    if (h) return h + 'h ' + m + 'm';
    if (m) return m + 'm ' + (s % 60) + 's';
    return s + 's';
  }

  function ms(t) {
    const v = t ? Date.parse(t) : NaN;
    return Number.isNaN(v) ? 0 : v;
  }

  function quotaRow(p, i) {
    const credits = p.limit_credits ? fmtTok(p.used_credits) + ' / ' + fmtTok(p.limit_credits) + ' credits' : '';
    return {
      key: 'q:' + i, title: [str(p.provider), str(p.group)].filter(Boolean).join(' · '),
      sub: [p.account && p.account !== '-' ? p.account : '', str(p.plan), str(p.window)].filter(Boolean).join(' · '),
      used: clampPct(p.used_percent), credits, resetsAt: ms(p.resets_at), resets: str(p.resets),
      state: str(p.state), note: str(p.note),
    };
  }

  function agentCard(a) {
    const daily = (Array.isArray(a.daily) ? a.daily : []).map((d) => ({ date: str(d.date), tokens: num(d.tokens), turns: num(d.turns) }));
    const models = (Array.isArray(a.models) ? a.models : []).map((m) => ({
      label: [str(m.provider), str(m.model)].filter(Boolean).join(' / ') || '(unknown)', tokens: num(m.tokens), turns: num(m.turns),
    }));
    models.sort((x, y) => y.tokens - x.tokens);
    return {
      key: 'a:' + str(a.agent), agent: str(a.agent) || '(unknown)', tokens: num(a.tokens), turns: num(a.turns),
      sessions: num(a.sessions), activeDays: num(a.active_days), note: str(a.note), models, daily,
      dailyMax: daily.reduce((n, d) => Math.max(n, d.tokens), 0),
    };
  }

  // Groups api[] rows by provider/profile, keeping input order; a blank model reads "(no model)".
  function groupApi(api) {
    const groups = new Map();
    for (const r of Array.isArray(api) ? api : []) {
      const key = [str(r.provider), str(r.profile)].filter(Boolean).join(' / ') || '(unknown)';
      if (!groups.has(key)) groups.set(key, { key: 'p:' + key, title: key, rows: [], today: 0, last30d: 0, allTime: 0 });
      const g = groups.get(key);
      const row = { model: str(r.model) || '(no model)', today: num(r.today), last30d: num(r.last_30d), allTime: num(r.all_time) };
      g.rows.push(row);
      g.today += row.today; g.last30d += row.last30d; g.allTime += row.allTime;
    }
    return Array.from(groups.values());
  }

  function buildUsage(u) {
    const x = u || {};
    const billing = x.billing || {};
    return {
      quotas: (Array.isArray(x.providers) ? x.providers : []).map(quotaRow),
      agents: (Array.isArray(x.agents) ? x.agents : []).map(agentCard),
      api: groupApi(x.api),
      footer: {
        windowDays: num(x.window_days), peak: num(x.peak_input_tokens_per_min),
        billing: [str(billing.mode), str(billing.provider)].filter(Boolean).join(' · '),
      },
    };
  }

  const api = { clampPct, fmtTok, formatCountdown, groupApi, buildUsage };
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  else root.UsageModel = api;
})(typeof self !== 'undefined' ? self : this);
