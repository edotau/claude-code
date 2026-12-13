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

  function usageTotal(u) {
    if (!u || typeof u !== 'object') return 0;
    return num(u.input_tokens) + num(u.output_tokens) + num(u.cache_read_tokens) + num(u.cache_creation_tokens) + num(u.reasoning_tokens);
  }

  function buildRebuiltUsage(x) {
    const daily = (Array.isArray(x.by_day) ? x.by_day : []).map((d) => ({
      date: str(d.key), tokens: usageTotal(d.usage), turns: num(d.usage && d.usage.calls),
    }));
    const dailyMax = daily.reduce((n, d) => Math.max(n, d.tokens), 0);
    const models = (Array.isArray(x.by_model) ? x.by_model : []).map((m) => ({
      label: str(m.key) || '(unknown)', tokens: usageTotal(m.usage), turns: num(m.usage && m.usage.calls),
    }));
    models.sort((a, b) => b.tokens - a.tokens);
    const agents = (Array.isArray(x.by_agent) ? x.by_agent : []).map((a, idx) => ({
      key: 'a:' + str(a.key), agent: str(a.key) || '(unknown)', tokens: usageTotal(a.usage),
      turns: num(a.usage && a.usage.calls), sessions: 0, activeDays: daily.length, note: str(a.billed_usd),
      models: idx === 0 ? models : [], daily: idx === 0 ? daily : [], dailyMax: idx === 0 ? dailyMax : 0,
    }));
    const apiGroups = (Array.isArray(x.by_provider) ? x.by_provider : []).map((p) => {
      const total = usageTotal(p.usage);
      return {
        key: 'p:' + str(p.key), title: str(p.key) || '(unknown)',
        rows: [{ model: str(p.billed_usd) || 'total', today: 0, last30d: total, allTime: total }],
        today: 0, last30d: total, allTime: total,
      };
    });
    const spanMs = Math.max(0, ms(x.generated_at) - ms(x.since));
    const windowDays = spanMs ? Math.max(1, Math.round(spanMs / 86400000)) : 0;
    const spend = x.spend || {};
    const spendText = str(x.billed_usd) || str(x.shadow_usd);
    return {
      quotas: (Array.isArray(x.quotas) ? x.quotas : []).map(quotaRow),
      agents,
      api: apiGroups,
      footer: { windowDays, peak: 0, billing: [str(spend.billing), str(x.billed_usd)].filter(Boolean).join(' · '), spendText },
    };
  }

  function buildUsage(u) {
    const x = u || {};
    if (Array.isArray(x.by_agent) || Array.isArray(x.by_model) || Array.isArray(x.by_provider)) {
      return buildRebuiltUsage(x);
    }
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

  function spendFromFooter(footer) {
    if (!footer) return '';
    if (footer.spendText) return str(footer.spendText);
    const parts = str(footer.billing).split(' · ').map((p) => p.trim());
    return parts.find((p) => p.startsWith('$')) || '';
  }

  function formatUsageStatusBar(model, nowMs, show) {
    const mode = show === 'left' ? 'left' : 'used';
    if (!model) return { text: '$(pulse) Usage', tooltip: 'Claude Code usage (loading...)', state: '' };
    const quotas = Array.isArray(model.quotas) ? model.quotas : [];
    const agents = Array.isArray(model.agents) ? model.agents : [];
    const lines = [];
    if (quotas.length > 0) {
      const q = quotas[0];
      const pct = Math.round(mode === 'left' ? Math.max(0, FULL - clampPct(q.used)) : clampPct(q.used));
      const cd = q.resetsAt ? formatCountdown(q.resetsAt, nowMs) : str(q.resets);
      const text = '$(pulse) ' + pct + '% ' + mode + (cd ? ' · ' + cd : '');
      for (const row of quotas) {
        const rPct = Math.round(mode === 'left' ? Math.max(0, FULL - clampPct(row.used)) : clampPct(row.used));
        const rCd = row.resetsAt ? formatCountdown(row.resetsAt, nowMs) : str(row.resets);
        lines.push([row.title || '(provider)', rPct + '% ' + mode, row.credits, rCd ? 'resets ' + rCd : ''].filter(Boolean).join(' · '));
      }
      for (const a of agents.slice(0, 4)) lines.push(a.agent + ': ' + fmtTok(a.tokens) + ' tok (' + a.turns + ' turns)');
      return { text, tooltip: lines.join('\n') || 'Claude Code usage', state: str(q.state) };
    }
    const totalTokens = agents.reduce((sum, a) => sum + num(a.tokens), 0);
    const spend = spendFromFooter(model.footer);
    const segs = [spend, totalTokens > 0 ? fmtTok(totalTokens) + ' tok' : ''].filter(Boolean);
    const text = '$(pulse) ' + (segs.length ? segs.join(' · ') : 'Usage');
    if (model.footer && model.footer.windowDays) lines.push('Window: ' + model.footer.windowDays + 'd');
    if (model.footer && model.footer.billing) lines.push('Billing: ' + model.footer.billing);
    for (const a of agents.slice(0, 5)) lines.push(a.agent + ': ' + fmtTok(a.tokens) + ' tok' + (a.note ? ' · ' + a.note : ''));
    return { text, tooltip: lines.join('\n') || 'Claude Code usage', state: '' };
  }

  const api = { clampPct, fmtTok, formatCountdown, groupApi, buildUsage, formatUsageStatusBar };
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  else root.UsageModel = api;
})(typeof self !== 'undefined' ? self : this);
