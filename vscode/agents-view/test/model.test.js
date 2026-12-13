'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { mapStatus, buildModel, diffModel, formatElapsed, planTick, shouldPost, detailPlan, stepId, dispatchTask } = require('../lib/model');

const NOW = Date.parse('2026-11-29T12:00:00Z');
const row = (id, owner, status, time, extra) => ({ depth: 0, dispatch: {
  id, owner, status, time, route: { agent: 'claude', provider: 'databricks', profile: 'dev', model: 'claude-sonnet-5-5' },
  description: 'do it', ...extra } });
const tree = {
  schema: 1,
  groups: [{ roots: [
    row('o1', 'old', 'ok', '2026-11-20T00:00:00Z', { duration_ms: 1000 }),
    row('r1', 'rec', 'ok', '2026-11-29T10:00:00Z', { duration_ms: 1000 }),
    row('a', 'live', 'running', '2026-11-29T11:00:00Z'),
    row('s', 'live', 'failed', '2026-11-29T11:00:00Z', { duration_ms: 1000 }),
  ] }],
};

test('status mapping', () => {
  assert.deepEqual(['running', 'finished', 'failed', 'stale', 'x'].map(mapStatus), ['running', 'ok', 'error', 'stale', 'unknown']);
});

test('grouping: live first, old hidden flag, full model id in the label', () => {
  const m = buildModel(tree, NOW);
  assert.deepEqual(m.sessions.map((s) => s.id), ['live', 'rec', 'old']);
  assert.deepEqual(m.sessions.map((s) => s.older), [false, false, true]);
  assert.equal(m.running, 1);
  const t = m.sessions[0].tasks;
  assert.equal(t[0].model, 'databricks-claude-sonnet-5-5');
  assert.equal(t[0].description, 'claude databricks-claude-sonnet-5-5: do it');
  assert.equal(t[1].status, 'error');
});

test('diff reports only changed ids', () => {
  const a = buildModel(tree, NOW);
  assert.equal(diffModel(a, buildModel(tree, NOW)).changed, false);
  const t2 = JSON.parse(JSON.stringify(tree));
  t2.groups[0].roots[2].dispatch.status = 'ok';
  const d = diffModel(a, buildModel(t2, NOW));
  assert.deepEqual(d, { changed: true, ids: ['a'] });
});

test('child dispatches are tasks of their owner and count as running', () => {
  const child = { ...row('x1', 'w', 'running', '2026-11-29T11:30:00Z'), depth: 1 };
  const t = { schema: 1, groups: [{ roots: [{ ...row('p1', 'w', 'running', '2026-11-29T11:00:00Z'), children: [child] }] }] };
  const m = buildModel(t, NOW);
  assert.equal(m.running, 2);
  assert.deepEqual(m.sessions[0].tasks.map((x) => [x.id, x.kind, x.depth]), [['p1', 'dispatch', 0], ['x1', 'dispatch', 1]]);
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

test('detail plan: expanded rows that changed or are still running', () => {
  const task = (status) => ({ task: { kind: 'dispatch', status }, sid: 's1' });
  const tasks = new Map([['a', task('running')], ['b', task('ok')], ['c', task('running')], ['e', task('ok')]]);
  const expanded = new Map([['a', true], ['b', true], ['e', true]]);
  assert.deepEqual(detailPlan(tasks, expanded, new Set(['b'])), ['a', 'b']);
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

test('dispatchTask prefers agent_type over route.agent in row label', () => {
  const t = dispatchTask({
    id: '20261211T050000.000-claude',
    status: 'running',
    agent_type: 'Explore',
    description: 'scan repo',
    route: { agent: 'claude', provider: 'databricks', profile: 'user-prod', model: 'claude-haiku-5-5', served: 'databricks-claude-haiku-5-5' },
  }, 0);
  assert.equal(t.agent, 'Explore');
  assert.equal(t.model, 'databricks-claude-haiku-5-5');
  assert.equal(t.description, 'Explore databricks-claude-haiku-5-5: scan repo');
});

test('dispatchTask carries error, errorKind, runner, and effort metadata', () => {
  const t = dispatchTask({
    id: '20261213T004738.667-gemini',
    status: 'failed',
    error_kind: 'usage',
    error: 'invalid model selection',
    route: { agent: 'gemini', provider: 'google', profile: 'gemini-api', model: 'gemini-3-8-flash', runner: 'cli', effort: 'high' },
  }, 0);
  assert.equal(t.route, 'google / gemini-api');
  assert.equal(t.errorKind, 'usage');
  assert.equal(t.error, 'invalid model selection');
  assert.equal(t.runner, 'cli');
  assert.equal(t.effort, 'high');
});
