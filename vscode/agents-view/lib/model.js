'use strict';
// Pure helpers: tree JSON -> grouped view model, dispatch detail messages, diffing, elapsed formatting.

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
  if (typeof route.served === 'string' && route.served) return route.served;
  const m = String(route.model || '');
  if (!m || route.provider !== 'databricks' || m.startsWith('databricks-') || m.startsWith('system.ai.')) return m;
  const prefix = route.surface === 'gateway' ? 'system.ai.' : 'databricks-';
  for (const fam of ['claude-', 'gpt-', 'gemini-', 'kimi-', 'glm-', 'amazon-', 'deepseek-']) {
    if (m.startsWith(fam)) return prefix + m;
  }
  return m;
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

// Row label "<agent> <model id>: <description>"; empty when the record has no description so callers fall back to the id.
function dispatchLabel(agent, model, desc) {
  const line = String(desc || '').split('\n')[0].trim();
  if (!line) return '';
  const who = [agent, model].filter(Boolean).join(' ');
  return who ? who + ': ' + line : line;
}

function dispatchTask(d, depth) {
  const t = dispatchTimes(d);
  const r = d.route && typeof d.route === 'object' ? d.route : null;
  const routeLabel = r ? [r.provider, r.profile].filter(Boolean).join(' / ') : first(d.route, d.provider);
  const prompt = (d.request && (d.request.prompt || d.request.task)) || '';
  const agent = first(d.agent_type, d.agent, r && r.agent);
  const model = first(d.model, displayRouteModel(r));
  return {
    id: d.id, kind: 'dispatch', status: mapStatus(d.status), description: dispatchLabel(agent, model, first(d.description, d.task, prompt)) || d.id,
    agent, model, started: t.started, ended: t.ended,
    tokens: tok(d.usage || d.tokens), task: first(d.task, prompt), route: routeLabel, log: first(d.log), depth: depth || 0,
    error: first(d.error), errorKind: first(d.error_kind), runner: first(r && r.runner), effort: first(r && r.effort),
  };
}

// A forced tick requested while one runs is remembered and re-run after it.
function planTick(busy, pending, force) {
  return busy ? { run: false, pending: pending || !!force } : { run: true, pending: false };
}

// A tick posts when the model changed, was forced, or must clear an error shown by an earlier tick.
function shouldPost(changed, force, lastError) {
  return !!(changed || force || lastError);
}

// Ids of expanded tasks that changed or are still running; their detail is re-read each tick.
function detailPlan(tasks, expanded, changed) {
  return [...tasks].filter(([id, e]) => expanded.get(id) && (changed.has(id) || e.task.status === 'running')).map(([id]) => id);
}

// Stable id of a step across polls: the backend's absolute seq, else (older binaries) window index plus time/tool.
function stepId(taskId, i, step) {
  if (step && typeof step.seq === 'number') return taskId + ':' + step.seq;
  return [taskId, i, (step && (step.at || step.tool || step.kind)) || ''].join('|');
}

const MAX_STEPS = 100;
const MAX_TEXT_LINES = 80;
const ARG_KEYS = ['command', 'file_path', 'path', 'pattern', 'url', 'query', 'description'];

// A tool_use's text is the call's JSON input for some agents and a status word for others; only the former has an arg.
function toolArg(text) {
  let o;
  try { o = JSON.parse(text); } catch (e) { return ''; }
  if (!o || typeof o !== 'object') return '';
  const k = ARG_KEYS.find((n) => typeof o[n] === 'string') || Object.keys(o).find((n) => typeof o[n] === 'string');
  return k ? String(o[k]).split('\n')[0].slice(0, 100) : '';
}

// Events log (tail --format json lines) -> panel steps: a tool_result joins its tool call, text chunks coalesce.
// seq is the event's index in the whole append-only log: readDetail tails every line each poll, never a window.
function eventSteps(events) {
  const steps = [];
  let open = null;
  (events || []).forEach((e, i) => {
    if (e.kind === 'tool_use') {
      open = { kind: 'tool', tool: e.tool_name || '', arg: toolArg(e.text), text: e.text || '', seq: i };
      steps.push(open);
    } else if (e.kind === 'tool_result') {
      const into = open && (!e.tool_name || open.tool === e.tool_name) ? open : null;
      if (into) into.text = [into.text, e.text].filter(Boolean).join('\n\n');
      else steps.push({ kind: 'tool', tool: e.tool_name || '', text: e.text || '', seq: i });
      open = null;
    } else if (e.kind === 'text' && e.text) {
      const last = steps[steps.length - 1];
      if (last && last.kind === 'text') last.text += e.text;
      else steps.push({ kind: 'text', text: e.text, seq: i });
      open = null;
    } else if (e.kind === 'error') {
      steps.push({ kind: 'error', text: e.text || 'error', error: true, seq: i });
      open = null;
    }
  });
  return steps.slice(-MAX_STEPS);
}

function stepLine(s) {
  if (s.kind !== 'tool') return '[' + s.kind + '] ' + s.text;
  return '[tool] ' + [s.tool || 'tool', s.arg].filter(Boolean).join(' ');
}

// Steps and result as one block: the webview draws it where it has no step list for a dispatch row.
function detailText(steps, result) {
  const lines = steps.map(stepLine).join('\n').split('\n');
  if (result) lines.push('', '--- result ---', ...String(result).split('\n'));
  return lines.slice(-MAX_TEXT_LINES).join('\n');
}

// res is `agents result --format json`; events are the parsed lines of `agents tail --format json`.
// The result is the streamed answer, else the record's error, so a failed dispatch still shows why.
function detailMessage(id, res, events) {
  const d = (res && res.dispatch) || {};
  const err = d.error ? 'error' + (d.error_kind ? ' (' + d.error_kind + ')' : '') + ': ' + d.error : '';
  const result = first(res && res.output, err);
  const steps = eventSteps(events).map((s, i) => ({ ...s, key: stepId(id, i, s) }));
  return { type: 'detail', id, steps, result, text: detailText(steps, result) };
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
  const sessions = groupTreeSessions(tree && tree.groups, now);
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

module.exports = { mapStatus, buildModel, formatElapsed, diffModel, planTick, shouldPost, detailPlan, stepId, dispatchTask, detailMessage };
