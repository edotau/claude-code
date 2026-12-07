'use strict';
// Pure helpers: tree JSON -> grouped view model, diffing, elapsed formatting.

const DAY_MS = 24 * 3600 * 1000;

const STATUS = {
  running: 'running', active: 'running', stale: 'stale',
  finished: 'ok', completed: 'ok', complete: 'ok', done: 'ok', ok: 'ok', success: 'ok',
  failed: 'error', error: 'error', killed: 'error', cancelled: 'error', canceled: 'error',
};

function mapStatus(raw) {
  return STATUS[String(raw || '').toLowerCase()] || 'unknown';
}

const first = (...v) => v.find(Boolean) || '';

function ms(t) {
  const v = t ? Date.parse(t) : NaN;
  return Number.isNaN(v) ? 0 : v;
}

function tok(t) {
  if (!t) return { in: 0, out: 0 };
  return { in: t.in || t.input_tokens || 0, out: t.out || t.output_tokens || 0 };
}

function displayRouteModel(route) {
  if (!route || typeof route !== 'object') return '';
  const m = String(route.model || '');
  if (!m || route.provider !== 'databricks' || m.startsWith('databricks-')) return m;
  for (const fam of ['claude-', 'gpt-', 'gemini-', 'kimi-', 'glm-']) {
    if (m.startsWith(fam)) return 'databricks-' + m;
  }
  return m;
}

function splitModel(desc) {
  const m = /^([A-Za-z0-9._-]+-[A-Za-z0-9._-]+): (.*)$/s.exec(desc || '');
  return m ? { model: m[1], description: m[2] } : { model: '', description: desc || '' };
}

function subagentTask(s) {
  const d = splitModel(s.description);
  return {
    id: s.id, kind: 'subagent', status: mapStatus(s.status), description: d.description || s.id,
    agent: s.type || s.agent || '', model: s.model || d.model, started: ms(s.started),
    ended: s.status === 'running' ? 0 : ms(s.updated), tokens: tok(s.tokens),
    transcript: s.transcript || '', lastTool: s.lastTool || '', depth: s.depth || 0,
  };
}

// goDuration parses a Go duration string ("1m3.5s", "850ms") into milliseconds; 0 when unparseable.
function goDuration(s) {
  const unit = { h: 3600000, m: 60000, s: 1000, ms: 1, us: 0.001, 'µs': 0.001, ns: 0.000001 };
  let total = 0;
  for (const [, n, u] of String(s || '').matchAll(/([\d.]+)(ms|us|µs|ns|h|m|s)/g)) total += parseFloat(n) * unit[u];
  return total;
}

// dispatchTimes anchors on the record's start time; duration gives a finished dispatch its end, independent of now.
function dispatchTimes(d) {
  const started = ms(d.started || d.time);
  const running = mapStatus(d.status) === 'running';
  if (!started) return { started: 0, ended: 0 };
  const dur = typeof d.duration_ms === 'number' && d.duration_ms > 0 ? d.duration_ms : goDuration(d.duration);
  return { started, ended: running ? 0 : started + dur };
}

function dispatchTask(d, depth) {
  const t = dispatchTimes(d);
  const r = d.route && typeof d.route === 'object' ? d.route : null;
  const routeLabel = r ? [r.provider, r.profile].filter(Boolean).join(' / ') : first(d.route, d.provider);
  const prompt = (d.request && (d.request.prompt || d.request.task)) || '';
  return {
    id: d.id, kind: 'dispatch', status: mapStatus(d.status), description: first(d.description, d.task, prompt, d.id),
    agent: first(d.agent, r && r.agent), model: first(d.model, displayRouteModel(r)), started: t.started, ended: t.ended,
    tokens: tok(d.usage || d.tokens), task: first(d.task, prompt), route: routeLabel, log: first(d.log), depth: depth || 0,
  };
}

function shellTask(s) {
  return {
    id: s.id, kind: 'shell', status: mapStatus(s.status), description: s.description || s.command || s.id,
    agent: '', model: '', started: ms(s.started), ended: ms(s.ended), tokens: tok(null),
    command: s.command || '', output: s.output || '',
  };
}

// Phase agents of every workflow, as tasks labelled "<workflow> / <phase>: <description>".
function workflowTasks(s) {
  const seen = new Set((s.subagents || []).map((a) => a.id));
  const out = [];
  for (const w of s.workflows || []) {
    for (const p of w.phases || []) {
      for (const a of p.agents || []) {
        if (seen.has(a.id)) continue;
        seen.add(a.id);
        const t = subagentTask(a);
        const label = [w.name || w.id, p.name].filter(Boolean).join(' / ');
        out.push({ ...t, kind: 'workflow', description: label + ': ' + t.description });
      }
    }
  }
  return out;
}

// Finds a subagent or workflow phase agent by id in one raw session.
function findAgent(s, id) {
  const all = (s.subagents || []).concat(...(s.workflows || []).map((w) => [].concat(...(w.phases || []).map((p) => p.agents || []))));
  return all.find((a) => a.id === id) || {};
}

// A forced tick requested while one runs is remembered and re-run after it.
function planTick(busy, pending, force) {
  return busy ? { run: false, pending: pending || !!force } : { run: true, pending: false };
}

// A tick posts when the model changed, was forced, or must clear an error shown by an earlier tick.
function shouldPost(changed, force, lastError) {
  return !!(changed || force || lastError);
}

// Expanded tasks to re-read: subagent/workflow ids grouped by session (one request each), the rest in `others`.
function detailPlan(tasks, expanded, changed) {
  const sessions = new Map();
  const others = [];
  for (const [id, e] of tasks) {
    if (!expanded.get(id) || !(changed.has(id) || e.task.status === 'running')) continue;
    if (e.task.kind !== 'subagent' && e.task.kind !== 'workflow') { others.push(id); continue; }
    if (!sessions.has(e.sid)) sessions.set(e.sid, []);
    sessions.get(e.sid).push(id);
  }
  return { sessions, others };
}

// Stable id of a step across polls: the backend's absolute seq, else (older binaries) window index plus time/tool.
function stepId(taskId, i, step) {
  if (step && typeof step.seq === 'number') return taskId + ':' + step.seq;
  return [taskId, i, (step && (step.at || step.tool || step.kind)) || ''].join('|');
}

function sessionModel(s, now) {
  const tasks = [].concat(
    (s.subagents || []).map(subagentTask),
    workflowTasks(s),
    (s.dispatches || []).map(dispatchTask),
    (s.shells || []).map(shellTask),
  );
  const updated = ms(s.updated);
  const live = !!s.live;
  return {
    id: s.id, title: first(s.title, s.name, s.id), cwd: first(s.cwd), branch: first(s.branch), live,
    updated, tasks, running: tasks.filter((t) => t.status === 'running').length,
    older: !live && s.status === 'idle' && now - updated > DAY_MS && !tasks.some((t) => t.status === 'running'),
  };
}

function groupTreeSessions(groups, now) {
  const bySess = new Map();
  const walk = (node) => {
    if (!node || !node.dispatch) return;
    const d = node.dispatch;
    const task = dispatchTask(d, node.depth || 0);
    const sid = first(d.owner, d.session_id, d.cwd, 'dispatches');
    let sess = bySess.get(sid);
    if (!sess) {
      sess = { id: sid, title: sid, cwd: first(d.cwd), branch: '', live: false, updated: 0, tasks: [], running: 0, older: false };
      bySess.set(sid, sess);
    }
    sess.tasks.push(task);
    const ts = Math.max(task.ended, task.started);
    if (ts > sess.updated) sess.updated = ts;
    if (task.status === 'running') { sess.running += 1; sess.live = true; }
    for (const c of node.children || []) walk(c);
  };
  for (const g of groups || []) for (const r of g.roots || []) walk(r);
  const out = [...bySess.values()];
  for (const s of out) s.older = !s.live && s.updated > 0 && now - s.updated > DAY_MS;
  return out;
}

function buildModel(tree, now) {
  const hasLegacy = tree && Array.isArray(tree.sessions);
  const sessions = hasLegacy
    ? tree.sessions.map((s) => sessionModel(s, now))
    : groupTreeSessions(tree && tree.groups, now);
  sessions.sort((a, b) => (b.live - a.live) || (b.updated - a.updated));
  return { sessions, running: sessions.reduce((n, s) => n + s.running, 0) };
}

function formatElapsed(startMs, endMs) {
  if (!startMs) return '';
  const sec = Math.max(0, Math.floor(((endMs || Date.now()) - startMs) / 1000));
  if (sec < 60) return sec + 's';
  if (sec < 3600) return Math.floor(sec / 60) + 'm ' + (sec % 60) + 's';
  return Math.floor(sec / 3600) + 'h ' + Math.floor((sec % 3600) / 60) + 'm';
}

// Returns task ids whose data changed, plus whether the session list changed at all.
function diffModel(prev, next) {
  const old = new Map();
  for (const s of (prev && prev.sessions) || []) for (const t of s.tasks) old.set(t.id, JSON.stringify(t));
  const ids = [];
  for (const s of next.sessions) for (const t of s.tasks) if (old.get(t.id) !== JSON.stringify(t)) ids.push(t.id);
  const shape = (m) => JSON.stringify((m ? m.sessions : []).map((s) => [s.id, s.title, s.live, s.older, s.updated, s.tasks.length]));
  return { changed: ids.length > 0 || shape(prev) !== shape(next), ids };
}

module.exports = { mapStatus, buildModel, formatElapsed, diffModel, splitModel, findAgent, planTick, shouldPost, detailPlan, stepId, dispatchTask };
