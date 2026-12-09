'use strict';
const test = require('node:test');
const assert = require('node:assert');
const fs = require('fs');
const path = require('path');
const { clampPct, formatCountdown, groupApi, buildUsage, formatUsageStatusBar } = require('../lib/usage-model');

const NOW = Date.parse('2026-11-29T12:00:00Z');

test('percent clamp', () => {
  assert.deepEqual([-5, 42.5, 140, 'x', undefined].map(clampPct), [0, 42.5, 100, 0, 0]);
});

test('countdown formatting', () => {
  assert.equal(formatCountdown(0, NOW), '');
  assert.equal(formatCountdown(NOW - 1000, NOW), 'now');
  assert.equal(formatCountdown(NOW + 45e3, NOW), '45s');
  assert.equal(formatCountdown(NOW + 125e3, NOW), '2m 5s');
  assert.equal(formatCountdown(NOW + 4 * 3600e3 + 60e3, NOW), '4h 1m');
  assert.equal(formatCountdown(NOW + 28 * 3600e3, NOW), '1d 4h');
});

test('api grouping by provider/profile with totals', () => {
  const g = groupApi([
    { provider: 'databricks', profile: 'dev', model: '', today: 1, last_30d: 10, all_time: 100 },
    { provider: 'nvidia', model: 'm2', last_30d: 5 },
    { provider: 'databricks', profile: 'dev', model: 'm1', today: 2, last_30d: 20, all_time: 200 },
  ]);
  assert.deepEqual(g.map((x) => [x.title, x.rows.length, x.last30d]), [['databricks / dev', 2, 30], ['nvidia', 1, 5]]);
  assert.equal(g[0].rows[0].model, '(no model)');
});

test('buildUsage tolerates missing fields', () => {
  const m = buildUsage({ providers: [{ provider: 'github', used_percent: 120 }], agents: [{ agent: 'copilot', models: null }] });
  assert.equal(m.quotas[0].used, 100);
  assert.equal(m.quotas[0].resetsAt, 0);
  assert.deepEqual(m.agents[0].models, []);
  assert.deepEqual(buildUsage(null).api, []);
});

test('buildUsage adapts rebuilt schema=1 by_agent/by_model/by_provider payload', () => {
  const m = buildUsage({
    schema: 1,
    since: '2026-11-27T00:00:00Z',
    generated_at: '2026-12-04T00:00:00Z',
    billed_usd: '$12.50',
    spend: { billing: 'api' },
    by_agent: [{ key: 'claude', usage: { input_tokens: 1000, output_tokens: 500, calls: 3 }, billed_usd: '$10.00' }],
    by_model: [{ key: 'databricks-claude-opus-5-5', usage: { input_tokens: 1000, output_tokens: 500, calls: 3 } }],
    by_provider: [{ key: 'databricks', usage: { input_tokens: 1000, output_tokens: 500, calls: 3 }, billed_usd: '$12.50' }],
  });
  assert.equal(m.agents[0].agent, 'claude');
  assert.equal(m.agents[0].tokens, 1500);
  assert.equal(m.agents[0].models[0].label, 'databricks-claude-opus-5-5');
  assert.equal(m.api[0].title, 'databricks');
  assert.equal(m.footer.windowDays, 7);
});

test('formatUsageStatusBar renders quota percentage/countdown and rebuilt spend/token fallback', () => {
  const quotaModel = buildUsage({
    providers: [{ provider: 'claude', group: 'pro', used_percent: 42, resets_at: new Date(NOW + 7500e3).toISOString(), state: 'ok' }],
  });
  assert.equal(formatUsageStatusBar(quotaModel, NOW, 'used').text, '$(pulse) 42% used · 2h 5m');
  assert.equal(formatUsageStatusBar(quotaModel, NOW, 'left').text, '$(pulse) 58% left · 2h 5m');

  const rebuiltModel = buildUsage({
    schema: 1,
    since: '2026-11-27T00:00:00Z',
    generated_at: '2026-12-04T00:00:00Z',
    billed_usd: '$12.50',
    spend: { billing: 'api' },
    by_agent: [{ key: 'claude', usage: { input_tokens: 1000, output_tokens: 500, calls: 3 } }],
  });
  const seg = formatUsageStatusBar(rebuiltModel, NOW, 'used');
  assert.equal(seg.text, '$(pulse) $12.50 · 1.5k tok');
  assert.match(seg.tooltip, /claude: 1\.5k tok/);
});

test('extension manifest views, commands, and menus stay wired to extension sources', () => {
  const root = path.resolve(__dirname, '..');
  const pkg = JSON.parse(fs.readFileSync(path.join(root, 'package.json'), 'utf8'));
  const entry = path.join(root, pkg.main);
  assert.ok(fs.existsSync(entry), 'manifest main entry must exist');
  assert.ok(Array.isArray(pkg.activationEvents) && pkg.activationEvents.includes('onStartupFinished'));

  const sources = [
    fs.readFileSync(entry, 'utf8'),
    fs.readFileSync(path.join(root, 'lib', 'usage-view.js'), 'utf8'),
  ].join('\n');
  for (const view of pkg.contributes.views.agentsView) {
    assert.ok(sources.includes(view.id), `view ${view.id} must be wired in extension sources`);
  }
  const declared = new Set(pkg.contributes.commands.map((c) => c.command));
  for (const cmd of declared) {
    assert.ok(sources.includes(cmd), `command ${cmd} must be registered in extension sources`);
  }
  for (const item of pkg.contributes.menus['view/title']) {
    assert.ok(declared.has(item.command), `menu command ${item.command} must be declared in contributes.commands`);
  }
});
