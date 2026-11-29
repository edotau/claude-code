'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { clampPct, formatCountdown, groupApi, buildUsage } = require('../lib/usage-model');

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
