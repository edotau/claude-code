'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { mapStatus, buildModel, diffModel, formatElapsed, findAgent, planTick, shouldPost, detailPlan, stepId, dispatchTask } = require('../lib/model');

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

test('workflow phase agents are tasks and count as running', () => {
  const t = { sessions: [{ id: 'w', live: true, workflows: [{ id: 'wf', name: 'build', phases: [
    { name: 'impl', agents: [{ id: 'x1', description: 'edit', status: 'running' }] }] }] }] };
  const m = buildModel(t, NOW);
  assert.equal(m.running, 1);
  assert.equal(m.sessions[0].tasks[0].kind, 'workflow');
  assert.equal(m.sessions[0].tasks[0].description, 'build / impl: edit');
  assert.equal(findAgent(t.sessions[0], 'x1').id, 'x1');
});

test('forced tick during a busy tick is kept pending', () => {
  assert.deepEqual(planTick(true, false, true), { run: false, pending: true });
  assert.deepEqual(planTick(false, true, false), { run: true, pending: false });
});

test('elapsed', () => {
  assert.equal(formatElapsed(0, 5), '');
  assert.equal(formatElapsed(1000, 66000), '1m 5s');
});

test('an unchanged model still posts to clear an earlier error', () => {
  assert.equal(shouldPost(false, false, ''), false);
  assert.equal(shouldPost(false, false, 'boom'), true);
  assert.equal(shouldPost(true, false, ''), true);
});

test('detail plan: one entry per session for expanded subagents, files separate', () => {
  const task = (kind, status) => ({ task: { kind, status }, sid: kind === 'dispatch' ? 'd' : 's1' });
  const tasks = new Map([['a', task('subagent', 'running')], ['b', task('workflow', 'ok')],
    ['c', task('subagent', 'running')], ['e', { task: { kind: 'subagent', status: 'ok' }, sid: 's2' }],
    ['f', task('dispatch', 'running')]]);
  const expanded = new Map([['a', true], ['b', true], ['e', true], ['f', true]]);
  const p = detailPlan(tasks, expanded, new Set(['b']));
  assert.deepEqual([...p.sessions], [['s1', ['a', 'b']]]);
  assert.deepEqual(p.others, ['f']);
});

test('step id keys on seq so a sliding window keeps surviving keys', () => {
  const win = (from, to) => Array.from({ length: to - from }, (_, i) => ({ seq: from + i, tool: 'Bash' }));
  const keys = (w) => w.map((s, i) => stepId('t', i, s));
  const a = keys(win(0, 100));
  const b = keys(win(50, 150));
  assert.deepEqual(b.slice(0, 50), a.slice(50));
  assert.equal(new Set([...a, ...b]).size, a.length + b.length - b.slice(0, 50).length);
  const old = { at: '2026-11-29T10:00:00Z', tool: 'Bash' };
  assert.notEqual(stepId('t', 2, old), stepId('t', 3, old));
});

test('dispatch timing is anchored on started and stable across polls', () => {
  const started = '2026-11-29T19:00:00Z';
  const t0 = Date.parse(started);
  const a = dispatchTask({ id: 'd1', status: 'ok', started, duration: '1m3.5s' });
  const b = dispatchTask({ id: 'd1', status: 'ok', started, duration: '1m3.5s' });
  assert.deepEqual(a, b);
  assert.equal(a.started, t0);
  assert.equal(a.ended, t0 + 63500);
  const live = dispatchTask({ id: 'd2', status: 'running', started, duration: '850ms' });
  assert.equal(live.started, t0);
  assert.equal(live.ended, 0);
  assert.equal(dispatchTask({ id: 'd3', status: 'ok' }).started, 0);
});

test('rebuilt schema=1 groups tree maps dispatches with full databricks model id', () => {
  const tree = {
    schema: 1,
    groups: [{
      roots: [{
        depth: 0,
        dispatch: {
          id: '20261204T214730.699-claude',
          status: 'ok',
          time: '2026-12-04T21:47:30Z',
          duration_ms: 4200,
          cwd: '/tmp/repo',
          session_id: 'sess-1',
          route: { agent: 'claude', provider: 'databricks', profile: 'dev', model: 'claude-opus-5-5' },
          usage: { input_tokens: 100, output_tokens: 50 },
        },
      }],
    }],
  };
  const m = buildModel(tree, Date.parse('2026-12-04T21:50:00Z'));
  assert.equal(m.sessions.length, 1);
  assert.equal(m.sessions[0].id, 'sess-1');
  const task = m.sessions[0].tasks[0];
  assert.equal(task.model, 'databricks-claude-opus-5-5');
  assert.equal(task.route, 'databricks / dev');
  assert.deepEqual(task.tokens, { in: 100, out: 50 });
});
