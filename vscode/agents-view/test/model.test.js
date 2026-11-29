'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { mapStatus, buildModel, diffModel, formatElapsed } = require('../lib/model');

const NOW = Date.parse('2026-11-29T12:00:00Z');
const tree = {
  sessions: [
    { id: 'old', status: 'idle', updated: '2026-11-20T00:00:00Z', subagents: [] },
    { id: 'rec', status: 'idle', updated: '2026-11-29T10:00:00Z', subagents: [] },
    { id: 'live', status: 'active', live: true, updated: '2026-11-29T11:00:00Z',
      subagents: [{ id: 'a', type: 'claude', description: 'databricks-claude-sonnet-5-5: do it', status: 'running' }],
      shells: [{ id: 's', command: 'make', status: 'killed' }] },
  ],
};

test('status mapping', () => {
  assert.deepEqual(['running', 'finished', 'failed', 'stale', 'x'].map(mapStatus), ['running', 'ok', 'error', 'stale', 'unknown']);
});

test('grouping: live first, old hidden flag, model split', () => {
  const m = buildModel(tree, NOW);
  assert.deepEqual(m.sessions.map((s) => s.id), ['live', 'rec', 'old']);
  assert.deepEqual(m.sessions.map((s) => s.older), [false, false, true]);
  assert.equal(m.running, 1);
  const t = m.sessions[0].tasks;
  assert.equal(t[0].model, 'databricks-claude-sonnet-5-5');
  assert.equal(t[0].description, 'do it');
  assert.equal(t[1].status, 'error');
});

test('diff reports only changed ids', () => {
  const a = buildModel(tree, NOW);
  assert.equal(diffModel(a, buildModel(tree, NOW)).changed, false);
  const t2 = JSON.parse(JSON.stringify(tree));
  t2.sessions[2].subagents[0].status = 'finished';
  const d = diffModel(a, buildModel(t2, NOW));
  assert.deepEqual(d, { changed: true, ids: ['a'] });
});

test('elapsed', () => {
  assert.equal(formatElapsed(0, 5), '');
  assert.equal(formatElapsed(1000, 66000), '1m 5s');
});
