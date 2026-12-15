// dag-flow: band of in-flight DAG calls (`run_goroutines`, `ctx_batch`) plus `/dag` and `/ultra-rotate`; always on.

import {
  arr,
  bool,
  cliBinary,
  disposeAll,
  isObject,
  num,
  runDocument,
  str,
  type CallWatcher,
  type Disposable,
  type Host,
  type JsonObject,
  type PromptComposer,
  type SubmitContext,
  resultLinesOf,
  type ToolCall,
  type ToolRowCall,
  type ToolStepState,
  type ToolTree,
  type ToolVerdict,
} from '../shared/host'

import { isPiExtensionAPI, type ExtensionAPI } from '../shared/pi'
import {
  DAG_COMPACT_PLAYBOOK,
  DAG_PATTERN_HINT,
  DAG_SESSION_PLAYBOOK,
  formatPatternAction,
  formatPatternTag,
  hasExplicitDagIntent,
  installPiDagFlow,
  matchPromptPatterns,
  renderPatternCatalog,
  scoreActionClauses,
} from './patterns'

const DAG_BAND = 'dag-flow'
const OPS_BAND = 'ops-flow'
const DAG_SCHEMAS = [1] as const
const ULTRA_SCHEMAS = [1] as const
const OPS_SCHEMAS = [1] as const
const OPS_TIMEOUT_MS = 180_000
const EXPAND_TIMEOUT_MS = 3_000
const MAX_GRAPH_EXPANSIONS = 4
const MAX_EXPANSION_CHARS = 3_000
const MAX_HISTORY = 8
const KEY_PREVIEW = 4
const COMPACT_CHARS = 80
const MAX_TREE_STEPS = 8
const STAGE_PREVIEW = 4
const GROUP_PREVIEW = 3
const TIERS: ReadonlySet<string> = new Set(['frontier', 'deep', 'standard'])
const ROTATE_FLAGS: ReadonlySet<string> = new Set([
  '--dry-run',
  '--no-databricks',
  '--no-offset-gemini',
  '--gemini-api',
])
const TOKEN_SAFE = /^[A-Za-z0-9_./:#-]+$/
const SETUP =
  '1-thread (main): mcp__harness-mods__run_goroutines (always on, zero subagent overhead) + <dag-execution> hint; ' +
  'multi-agent: claude-code graph split / workflow run / agents dispatch --mode goroutines'

export type DagTopology = {
  readonly levels: readonly (readonly string[])[]
  readonly depth: number
  readonly writers: number
  readonly rules: number
  readonly missingDeps: readonly string[]
  readonly cycleKeys: readonly string[]
  readonly flow: string
}

// What a DAG call is doing, named for the band: tasks, dependent tasks, a command batch or a CLI run.
export type DagVerb = 'parallel' | 'concurrent' | 'batch' | 'dispatch' | 'workflow'

export type DagCall = {
  readonly tool: string
  readonly verb: DagVerb
  readonly count: number
  readonly detail: string
  readonly topology?: DagTopology
  readonly description?: string
}

export type DagTaskOutcome = {
  readonly key: string
  readonly status: string
  readonly attempts: number
  readonly durationMs: number
}

export type DagHistoryEntry = {
  readonly tool: string
  readonly verb: DagVerb
  readonly description?: string
  readonly count: number
  readonly status: string
  readonly durationMs: number
  readonly limit?: string
  readonly flow: string
  readonly tasks: readonly DagTaskOutcome[]
}

const plural = (n: number, word: string): string => `${n} ${word}${n === 1 ? '' : 's'}`

export type DagComplexityTier = 'low' | 'medium' | 'high'
export type DagEnforceMode = 'strict' | 'advisory'

export type DagComplexity = {
  readonly tier: DagComplexityTier
  readonly score: number
  readonly reasons: readonly string[]
}

const DAG_PATH_RE = /(?:internal|cmd|mods|skills|rules|docs|agents)\/[A-Za-z0-9_./*-]+|\b[A-Za-z0-9_-]+\.(?:go|ts|tsx|py|yaml|md)\b|@(?:slice|impact):[A-Za-z0-9_./:#-]+/g
const DAG_SIGNALS: readonly string[] = [
  'in parallel',
  'concurrently',
  'dag',
  'goroutines',
  'refactor',
  'sweep',
  'implement',
  'migrate',
  'fan out',
  'fan-out',
  'audit',
  'evaluate',
  'benchmark',
  'across ',
  'wave',
  'lanes',
  'worktrees',
  'subagents',
  'followed by',
  ' && ',
]

const countListLines = (cleaned: string): number => {
  let count = 0
  for (const rawLine of cleaned.split('\n')) {
    if (/^(?:[-*]|\d+[.)])\s+/.test(rawLine.trim())) count++
  }
  return count
}

const countPathTargets = (cleaned: string): number => {
  const paths = new Set<string>()
  for (const m of cleaned.matchAll(DAG_PATH_RE)) {
    const tok = m[0]
    if (tok !== undefined && tok !== '') paths.add(tok)
  }
  return paths.size
}

const countDagSignals = (lower: string): number => {
  let hits = 0
  for (let i = 0; i < DAG_SIGNALS.length; i++) {
    const sig = DAG_SIGNALS[i] ?? ''
    if (sig !== '' && lower.includes(sig)) hits++
  }
  return hits
}

// Classifies prompt complexity into low, medium, or high for automatic 1-thread and multi-stage DAG execution.
export const classifyDagComplexity = (prompt: string): DagComplexity => {
  const cleaned = stripCodeSpans(prompt).trim()
  if (cleaned.length < 32 || cleaned.startsWith('/')) return { tier: 'low', score: 0, reasons: [] }
  let score = 0
  const reasons: string[] = []
  const listLines = countListLines(cleaned)
  if (listLines >= 2) {
    score += listLines >= 4 ? 3 : 2
    reasons.push(`${listLines} list steps`)
  }
  const pathCount = countPathTargets(cleaned)
  if (pathCount >= 2) {
    score += pathCount >= 4 ? 3 : 2
    reasons.push(`${pathCount} targets`)
  } else if (pathCount === 1) {
    score += 1
  }
  const lower = cleaned.toLowerCase()
  const sigHits = countDagSignals(lower)
  if (sigHits >= 1) {
    score += Math.min(2, sigHits)
    reasons.push(sigHits >= 2 ? `${sigHits} multi-step signals` : 'multi-step signal')
  }
  if (hasExplicitDagIntent(lower)) {
    score += 1
    reasons.push('explicit DAG intent')
  }
  const clauseScore = scoreActionClauses(lower)
  if (clauseScore > 0) {
    score += clauseScore
    reasons.push('multi-action turn')
  }
  const tier: DagComplexityTier = score >= 5 ? 'high' : score >= 3 ? 'medium' : 'low'
  return { tier, score, reasons }
}

const cliDagCommand = (cmd: string): string | null => {
  const m = /\bclaude-code\s+(workflow\s+run|clean\s[^\n]*--doc-sweep|plan\s+run|review\s+run|graph\s+split|agents\s+dispatch)\b/.exec(cmd)
  if (m === null) return null
  const sub = m[1] ?? ''
  if (sub === 'agents dispatch' && !cmd.includes('--mode goroutines') && !cmd.includes('--brief')) return null
  return sub
}

const isDagToolName = (name: string): boolean => {
  const base = name.includes('__') ? (name.slice(name.lastIndexOf('__') + 2)) : name
  return (
    base === 'run_goroutines' ||
    base === 'ctx_batch' ||
    base === 'run_script' ||
    base === 'verify_changes' ||
    base === 'worktree_lane' ||
    base === 'fleet_sync'
  )
}

const isSequentialLookupCommand = (cmd: string): boolean => {
  if (cmd.includes('claude-code')) return false
  return /^(?:rtk\s+)?(?:rg|grep|git\s+grep|find|go\s+test|git\s+log)\b/.test(cmd.trim())
}

const toolOf = (name: string): 'run_goroutines' | 'ctx_batch' | null => {
  if (name === 'run_goroutines' || name.endsWith('__run_goroutines')) return 'run_goroutines'
  if (name === 'ctx_batch' || name.endsWith('__ctx_batch')) return 'ctx_batch'
  return null
}

const keysOf = (tasks: readonly unknown[]): string => {
  const keys = tasks.flatMap(task => (isObject(task) && str(task['key']) !== '' ? [str(task['key'])] : []))
  const shown = keys.slice(0, KEY_PREVIEW).join(', ')
  return keys.length > KEY_PREVIEW ? `${shown}, +${keys.length - KEY_PREVIEW}` : shown
}

const formatStage = (keys: readonly string[]): string => {
  if (keys.length === 1) return keys[0] ?? ''
  const shown = keys.slice(0, GROUP_PREVIEW).join(', ')
  const rest = keys.length > GROUP_PREVIEW ? `, +${keys.length - GROUP_PREVIEW}` : ''
  return `[${shown}${rest}]`
}

export const formatAirflowFlow = (levels: readonly (readonly string[])[]): string => {
  const shown = levels.slice(0, STAGE_PREVIEW).map(formatStage)
  if (levels.length > STAGE_PREVIEW) shown.push(`…(+${levels.length - STAGE_PREVIEW})`)
  return shown.join(' >> ')
}

const hasNonEmptyString = (raw: unknown): boolean => {
  if (!Array.isArray(raw)) return false
  for (let i = 0; i < raw.length; i++) if (str(raw[i]) !== '') return true
  return false
}

const collectTaskDeps = (t: JsonObject): string[] => {
  const out: string[] = []
  const after = t['after']
  if (Array.isArray(after)) {
    for (let i = 0; i < after.length; i++) {
      const s = str(after[i])
      if (s !== '') out.push(s)
    }
  }
  const needs = t['needs']
  if (Array.isArray(needs)) {
    for (let i = 0; i < needs.length; i++) {
      const s = str(needs[i])
      if (s !== '') out.push(s)
    }
  }
  return out
}

// Pure DAG topology analysis: critical-path depth, stage flow, writer and rule counts, dependency and cycle warnings.
export const analyzeDagTasks = (tasks: readonly unknown[]): DagTopology => {
  const keys: string[] = []
  const indexByKey = new Map<string, number>()
  const depsList: string[][] = []
  let writers = 0
  let rules = 0
  for (let i = 0; i < tasks.length; i++) {
    const t = tasks[i]
    if (!isObject(t)) continue
    const key = str(t['key']) || `task-${i + 1}`
    let idx = indexByKey.get(key)
    if (idx === undefined) {
      idx = keys.length
      indexByKey.set(key, idx)
      keys.push(key)
      depsList.push([])
    }
    depsList[idx] = collectTaskDeps(t)
    if (!bool(t['read_only']) && hasNonEmptyString(t['owns'])) writers++
    if (str(t['trigger_rule']) !== '' || num(t['retries']) > 0) rules++
  }
  const n = keys.length
  const inDegree = new Int32Array(n)
  const children: number[][] = Array.from({ length: n }, () => [])
  const missingDeps: string[] = []
  const missingSet = new Set<string>()
  const edgeSeen = new Int32Array(n).fill(-1)
  for (let i = 0; i < n; i++) {
    const deps = depsList[i]
    if (deps === undefined || deps.length === 0) continue
    const key = keys[i] ?? ''
    for (let j = 0; j < deps.length; j++) {
      const dep = deps[j] ?? ''
      const pIdx = indexByKey.get(dep)
      if (pIdx === undefined) {
        const pair = `${key}->${dep}`
        if (!missingSet.has(pair)) {
          missingSet.add(pair)
          missingDeps.push(pair)
        }
        continue
      }
      if (edgeSeen[pIdx] === i) continue
      edgeSeen[pIdx] = i
      inDegree[i] = (inDegree[i] ?? 0) + 1
      children[pIdx]?.push(i)
    }
  }
  const levels: string[][] = []
  let frontier: number[] = []
  for (let i = 0; i < n; i++) if (inDegree[i] === 0) frontier.push(i)
  let visited = 0
  while (frontier.length > 0) {
    const stageKeys: string[] = []
    const next: number[] = []
    for (let i = 0; i < frontier.length; i++) {
      const u = frontier[i] ?? 0
      stageKeys.push(keys[u] ?? '')
      visited++
      const kids = children[u]
      if (kids === undefined) continue
      for (let j = 0; j < kids.length; j++) {
        const v = kids[j] ?? 0
        const deg = (inDegree[v] ?? 1) - 1
        inDegree[v] = deg
        if (deg === 0) next.push(v)
      }
    }
    levels.push(stageKeys)
    frontier = next
  }
  const cycleKeys: string[] = []
  if (visited < n) {
    for (let i = 0; i < n; i++) if ((inDegree[i] ?? 0) > 0) cycleKeys.push(keys[i] ?? '')
  }
  const notes: string[] = []
  if (cycleKeys.length > 0) notes.push(`cycle:${cycleKeys.slice(0, 3).join(',')}`)
  if (missingDeps.length > 0) notes.push(`missing:${missingDeps.slice(0, 2).join(',')}`)
  const baseFlow = formatAirflowFlow(levels)
  const flow = notes.length > 0 ? `${baseFlow}${baseFlow !== '' ? ' ' : ''}[${notes.join('; ')}]` : baseFlow
  return { levels, depth: levels.length, writers, rules, missingDeps, cycleKeys, flow }
}

export const describeCall = (name: string, input: unknown): DagCall | null => {
  const body = isObject(input) ? input : {}
  if (name === 'Bash') {
    const cmd = str(body['command'])
    const sub = cliDagCommand(cmd)
    if (sub === null) return null
    return { tool: 'workflow', verb: sub === 'agents dispatch' ? 'dispatch' : 'workflow', count: 1, detail: `claude-code ${sub}` }
  }
  const tool = toolOf(name)
  if (tool === null) return null
  if (tool === 'ctx_batch') return { tool, verb: 'batch', count: arr(body['commands']).length, detail: '' }
  const tasks = arr(body['tasks'])
  const policy = str(body['policy'], 'all') || 'all'
  const topology = analyzeDagTasks(tasks)
  const meta = [policy]
  if (topology.depth > 0) meta.push(`d=${topology.depth}`)
  if (topology.writers > 0) meta.push(`${topology.writers}w`)
  if (topology.rules > 0) meta.push(`${topology.rules}r`)
  if (topology.cycleKeys.length > 0) meta.push('cycle!')
  if (topology.missingDeps.length > 0) meta.push('missing-dep!')
  const preview = topology.flow || keysOf(tasks)
  const description = str(body['description']).trim()
  return {
    tool,
    verb: topology.depth > 1 ? 'concurrent' : 'parallel',
    count: tasks.length,
    detail: `${meta.join(', ')}${preview !== '' ? `): ${preview}` : ')'}`,
    topology,
    ...(description !== '' ? { description } : {}),
  }
}

// A band row as agent rows draw it: `goroutines` in the name column, then `<verb>: <description>`.
const rowOf = (verb: DagVerb, text: string): string => `${'goroutines'.padEnd(16)}${verb}: ${text}`

// What a call says it is for, else what it runs: its flow or keys, its command count, or the CLI verb.
const textOf = (call: DagCall): string => {
  if (call.description !== undefined) return call.description
  if (call.tool === 'ctx_batch') return plural(call.count, 'command')
  if (call.tool === 'workflow') return call.detail
  return call.topology?.flow || plural(call.count, 'task')
}

const summaryLine = (call: DagCall): string => rowOf(call.verb, textOf(call))

const clipText = (text: string): string => (text.length > COMPACT_CHARS ? `${text.slice(0, COMPACT_CHARS - 1)}…` : text)

// What one run_goroutines task runs, as its tree line names it: the key, then its call, slice or script head.
const taskText = (task: unknown): string => {
  if (!isObject(task)) return '?'
  const rawScript =
    str(task['script']) ||
    str(task['code']) ||
    (isObject(task['script']) ? str(task['script']['code']) || str(task['script']['script']) : '')
  const what =
    str(task['call']) ||
    formatPatternAction(task) ||
    (rawScript.trim().split('\n')[0] ?? '') ||
    str(task['prompt'])
  const tag = formatPatternTag(task)
  return clipText(`${str(task['key'], '?')}  ${what.replace(/\s+/g, ' ').trim()}${tag}`.trim())
}

const stepState = (status: string | undefined, call: ToolRowCall): ToolStepState => {
  if (status === undefined) return call.isRunning ? 'running' : call.isErrored ? 'failed' : 'done'
  return ['passed', 'ok', 'done', 'success'].includes(status) ? 'done' : status === 'running' ? 'running' : 'failed'
}

const capSteps = (steps: ToolTree['steps'], state: ToolStepState): ToolTree['steps'] =>
  steps.length > MAX_TREE_STEPS ? [...steps.slice(0, MAX_TREE_STEPS - 1), { state, text: `… ${steps.length - MAX_TREE_STEPS + 1} more` }] : steps

const formatMs = (ms: number): string => (ms >= 1000 ? `${(ms / 1000).toFixed(1)}s` : `${Math.round(ms)}ms`)

// A collapsed run_goroutines or ctx_batch row as a tree: its state and summary, then one line per task or command.
export const compactCall = (call: ToolRowCall): ToolTree | undefined => {
  const dag = toolOf(call.name) === null ? null : describeCall(call.name, call.input)
  if (dag === null) return undefined
  const state: ToolStepState = call.isRunning ? 'running' : call.isErrored ? 'failed' : 'done'
  const text = call.isRunning || call.output === undefined ? '' : resultLinesOf(call.output).join('\n')
  const body = isObject(call.input) ? call.input : {}
  if (dag.tool === 'ctx_batch') {
    const exits = [...text.matchAll(/^=== Command: .* \(exit (\d+)\) ===$/gm)].map(m => m[1])
    const steps = arr(body['commands']).map((cmd, i) => {
      const exit = exits[i]
      return { state: stepState(exit === undefined ? undefined : exit === '0' ? 'ok' : 'failed', call), text: clipText(str(cmd).replace(/\s+/g, ' ')) }
    })
    return { state, name: 'batch', text: plural(dag.count, 'command'), right: '', steps: capSteps(steps, state) }
  }
  const outcome = text !== '' ? parseRunOutcome(text, false, 0) : undefined
  const byKey = new Map((outcome?.tasks ?? []).map(t => [t.key, t.status]))
  const steps = arr(body['tasks']).map(task => ({
    state: stepState(isObject(task) ? byKey.get(str(task['key'])) : undefined, call),
    text: taskText(task),
  }))
  const head = dag.description !== undefined ? `${clipText(dag.description)} · ` : ''
  return {
    state,
    name: 'goroutines',
    text: `${head}${plural(dag.count, 'task')}`,
    right: outcome !== undefined && outcome.durationMs > 0 ? formatMs(outcome.durationMs) : '',
    steps: capSteps(steps, state),
  }
}

export const parseRunOutcome = (text: string, background: boolean, fallbackMs: number): Omit<DagHistoryEntry, 'tool' | 'verb' | 'description' | 'count' | 'flow'> => {
  let status = background ? 'background' : 'done'
  let durationMs = fallbackMs
  let limit: string | undefined
  const head = /^goroutines:\s+status=(\S+)\s+tasks=\d+\s+duration_ms=(\d+)(?:\s+limit=(\S+))?/m.exec(text)
  if (head !== null) {
    status = head[1] ?? status
    const parsedMs = Number(head[2])
    if (Number.isFinite(parsedMs)) durationMs = parsedMs
    if (head[3] !== undefined && head[3] !== '') limit = head[3]
  }
  const tasks: DagTaskOutcome[] = []
  const re = /^--- \[([^\]]+)\] status=(\S+)(?: attempts=(\d+))? \((\d+)ms\) ---$/gm
  for (const m of text.matchAll(re)) {
    tasks.push({
      key: m[1] ?? '?',
      status: m[2] ?? '?',
      attempts: m[3] !== undefined ? Number(m[3]) : 1,
      durationMs: Number(m[4] ?? 0),
    })
  }
  return limit !== undefined ? { status, durationMs, limit, tasks } : { status, durationMs, tasks }
}

const historyLine = (entry: DagHistoryEntry): string => {
  const extras = entry.tasks
    .filter(t => t.status !== 'passed' || t.attempts > 1)
    .slice(0, 4)
    .map(t => (t.attempts > 1 ? `${t.key}:${t.status}(${t.attempts}x)` : `${t.key}:${t.status}`))
  const note = extras.length > 0 ? ` [${extras.join(', ')}]` : ''
  const text = entry.description ?? (entry.flow !== '' ? entry.flow : plural(entry.count, 'task'))
  return `  ${rowOf(entry.verb, text)} · ${entry.status}${note}`
}

const statusText = (
  active: ReadonlyMap<string, { readonly call: DagCall; readonly startedAt: number }>,
  history: readonly DagHistoryEntry[],
  mode: DagEnforceMode,
  turnTier: DagComplexityTier,
): string => {
  const live = active.size === 0 ? 'no DAG calls in flight' : [...active.values()].map(a => summaryLine(a.call)).join('\n')
  const recent = history.length === 0 ? '' : `\nrecent DAG runs (${history.length}):\n${history.map(historyLine).join('\n')}`
  return `${live}  [mode=${mode}, turn=${turnTier}]${recent}\n${SETUP}`
}

type DagController = Disposable & {
  status(): string
  mode(): DagEnforceMode
  setMode(next: DagEnforceMode): void
  onPromptComplexity(cx: DagComplexity, patterns?: readonly string[]): void
}

const dagTracker = (host: Host): DagController => {
  const active = new Map<string, { readonly call: DagCall; readonly startedAt: number }>()
  const history: DagHistoryEntry[] = []
  let enforceMode: DagEnforceMode = 'strict'
  let turnTier: DagComplexityTier = 'low'
  let matchedPatterns: readonly string[] = []
  let dagSatisfied = false
  let enforcedOnce = false
  let agentSpawns = 0
  let seqLookups = 0

  const paint = (): void => {
    host.ui.setBand(DAG_BAND, active.size > 0 ? [...active.values()].map(a => summaryLine(a.call)) : null, 'prompt')
  }

  const endTurn = (): void => {
    enforcedOnce = false
    agentSpawns = 0
    seqLookups = 0
    paint()
  }

  const resetSession = (): void => {
    turnTier = 'low'
    dagSatisfied = false
    endTurn()
  }

  const decide = (call: ToolCall): ToolVerdict => {
    if (call.agentId !== undefined) return { allow: true }
    const body = isObject(call.input) ? call.input : {}
    if (isDagToolName(call.name) || (call.name === 'Bash' && cliDagCommand(str(body['command'])) !== null)) {
      dagSatisfied = true
      return { allow: true }
    }
    if (enforceMode !== 'strict' || dagSatisfied || enforcedOnce) return { allow: true }
    const agentLimit = turnTier === 'high' ? 2 : 3
    const lookupLimit = turnTier === 'high' ? 3 : 4
    if (turnTier !== 'low' && (call.name === 'Agent' || call.name === 'Task')) {
      agentSpawns++
      if (agentSpawns >= agentLimit) {
        enforcedOnce = true
        return {
          allow: false,
          reason: `dag-flow (strict): ${turnTier}-complexity task — batch independent steps in 1-thread mcp__harness-mods__run_goroutines (zero subagent overhead) or use ctx_batch / claude-code graph split / workflow run / agents dispatch --mode goroutines instead of sequential subagent spawns.`,
        }
      }
      return { allow: true }
    }
    const isLookup =
      call.name === 'Read' ||
      call.name === 'Grep' ||
      call.name === 'Glob' ||
      (call.name === 'Bash' && isSequentialLookupCommand(str(body['command'])))
    if (isLookup) {
      seqLookups++
      if (seqLookups >= lookupLimit) {
        enforcedOnce = true
        const hint = matchedPatterns.length > 0 ? ` Suggested: ${matchedPatterns[0]}.` : ''
        return {
          allow: false,
          reason: `dag-flow (strict): 1-thread main turn made ${seqLookups} sequential single-target reads/lookups — batch remaining independent reads, searches, slices, and checks in mcp__harness-mods__run_goroutines (read_only: true, zero subagent overhead) or ctx_batch.${hint}`,
        }
      }
    }
    return { allow: true }
  }

  const watcher: CallWatcher = call => {
    const info = describeCall(call.name, call.input)
    if (info === null) return
    if (call.agentId === undefined) dagSatisfied = true
    const startedAt = Date.now()
    active.set(call.id, { call: info, startedAt })
    paint()
    return output => {
      active.delete(call.id)
      const outcome = parseRunOutcome(output.text, output.background, Math.max(0, Date.now() - startedAt))
      const entry: DagHistoryEntry = {
        tool: info.tool,
        verb: info.verb,
        ...(info.description !== undefined ? { description: info.description } : {}),
        count: info.count,
        flow: info.topology?.flow ?? (info.tool === 'workflow' ? info.detail : ''),
        ...outcome,
      }
      history.unshift(entry)
      if (history.length > MAX_HISTORY) history.length = MAX_HISTORY
      paint()
    }
  }

  const watch = host.tools.watch(watcher)
  const intercept = host.tools.intercept(decide)
  const onTurnEnd = host.session.onTurnComplete(endTurn)
  const onReset = host.session.onReset(resetSession)

  return {
    status: () => statusText(active, history, enforceMode, turnTier),
    mode: () => enforceMode,
    setMode(next: DagEnforceMode) {
      enforceMode = next
      paint()
    },
    onPromptComplexity(cx: DagComplexity, patterns: readonly string[] = []) {
      turnTier = cx.tier
      matchedPatterns = patterns
      dagSatisfied = false
      endTurn()
    },
    dispose() {
      watch.dispose()
      intercept.dispose()
      onTurnEnd.dispose()
      onReset.dispose()
      active.clear()
      history.length = 0
      host.ui.setBand(DAG_BAND, null, 'prompt')
    },
  }
}

export const parseDagArgs = (
  args: string,
):
  | { readonly action: 'status' | 'patterns' | 'plan' | 'workflow' | 'split'; readonly argv: readonly string[]; readonly band?: string }
  | { readonly action: 'mode'; readonly value?: DagEnforceMode }
  | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  const action = tokens[0] ?? 'status'
  const rest = tokens.slice(1)
  if (action === 'status') return { action: 'status', argv: [] }
  if (action === 'patterns') return { action: 'patterns', argv: [] }
  if (action === 'mode') {
    const next = rest[0]
    if (next === undefined) return { action: 'mode' }
    if (rest.length > 1 || (next !== 'strict' && next !== 'advisory')) {
      return { error: 'usage: /dag mode [strict|advisory]' }
    }
    return { action: 'mode', value: next }
  }
  if (action === 'plan') {
    const file = rest[0] ?? ''
    if (file === '' || rest.length > 1 || !TOKEN_SAFE.test(file)) return { error: 'usage: /dag plan <file>' }
    return {
      action: 'plan',
      argv: ['plan', 'run', '--dry-run', file, '--format', 'json'],
      band: `dag · inspecting plan ${file}…`,
    }
  }
  if (action === 'workflow') {
    const skill = rest[0] ?? ''
    if (rest.length > 1 || (skill !== '' && !TOKEN_SAFE.test(skill))) return { error: 'usage: /dag workflow [<skill>]' }
    return {
      action: 'workflow',
      argv: ['workflow', 'inspect', ...(skill !== '' ? [skill] : []), '--format', 'json'],
      band: `dag · inspecting workflow${skill !== '' ? ` ${skill}` : ' lifecycle'}…`,
    }
  }
  if (action === 'split') {
    if (rest.length === 0 || rest.some(p => p.startsWith('-') || !TOKEN_SAFE.test(p))) {
      return { error: 'usage: /dag split <path>...' }
    }
    return {
      action: 'split',
      argv: ['graph', 'split', '--by', 'layer', ...rest, '--format', 'json'],
      band: `dag · computing layer DAG split for ${rest.length} target(s)…`,
    }
  }
  return { error: 'usage: /dag [status | patterns | mode [strict|advisory] | plan <file> | workflow [<skill>] | split <path>...]' }
}

export const renderDagPreview = (action: 'plan' | 'workflow' | 'split', doc: JsonObject): string => {
  if (action === 'plan') {
    const waves = arr(doc['waves']).map(w => arr(w).map(k => str(k)).filter(Boolean))
    const ready = arr(doc['ready']).map(k => str(k)).filter(Boolean)
    const preflight = arr(doc['preflight']).filter(isObject)
    const blocked = preflight.filter(r => str(r['reason']) !== '')
    const lines = [
      `dag plan ${str(doc['plan'], '?')}: ${num(doc['orders'])} orders, ${waves.length} waves, ${ready.length} ready`,
    ]
    if (waves.length > 0) lines.push(`  flow: ${formatAirflowFlow(waves)}`)
    if (ready.length > 0) lines.push(`  ready: ${ready.join(', ')}`)
    if (blocked.length > 0) {
      lines.push(`  preflight blocked (${blocked.length}): ${blocked.map(r => `${str(r['order'])}(${str(r['reason'])})`).join(', ')}`)
    }
    return lines.join('\n')
  }
  if (action === 'workflow') {
    const stages = arr(doc['stages']).filter(isObject)
    if (stages.length > 0 || str(doc['name']) !== '') {
      const topo = analyzeDagTasks(stages)
      const missing = arr(doc['missing_builtins']).map(v => str(v)).filter(Boolean)
      const notes = arr(doc['notes']).map(v => str(v)).filter(Boolean)
      const lines = [`dag workflow ${str(doc['name'], '?')}: ${stages.length} stages, depth=${topo.depth}`]
      if (topo.flow !== '') lines.push(`  flow: ${topo.flow}`)
      if (missing.length > 0) lines.push(`  missing builtins: ${missing.join(', ')}`)
      if (notes.length > 0) lines.push(`  notes: ${notes.length}`)
      return lines.join('\n')
    }
    const phases = arr(doc['phases']).filter(isObject)
    const findings = arr(doc['findings']).filter(isObject)
    const flow = phases.map(p => `${str(p['key'], '?')}${bool(p['optional']) ? '?' : ''}`).join(' >> ')
    const lines = [`dag lifecycle (${str(doc['path'], 'skills/lifecycle.yaml')}): ${phases.length} phases, ${findings.length} findings`]
    if (flow !== '') lines.push(`  flow: ${flow}`)
    return lines.join('\n')
  }
  const split = isObject(doc['split']) ? doc['split'] : {}
  const parts = arr(split['parts']).filter(isObject)
  const byWave = new Map<number, string[]>()
  for (const p of parts) {
    const w = num(p['wave'], 1)
    const label = `${str(p['id'], '?')}:${str(p['layer'], str(p['root'], '?'))}`
    const bucket = byWave.get(w) ?? []
    bucket.push(label)
    byWave.set(w, bucket)
  }
  const orderedLevels = [...byWave.entries()].sort((a, b) => a[0] - b[0]).map(([, labels]) => labels)
  const lines = [
    `dag split (${str(split['by'], 'layer')}): ${parts.length} parts across ${num(split['waves'], orderedLevels.length)} waves, intra_wave_edges=${num(split['intra_wave_edges'])}`,
  ]
  if (orderedLevels.length > 0) lines.push(`  flow: ${formatAirflowFlow(orderedLevels)}`)
  for (const p of parts.slice(0, 6)) {
    lines.push(`  w${num(p['wave'], 1)} ${str(p['id'], '?').padEnd(6)} ${str(p['root'], '?')} (${num(p['files'])} files, ${num(p['lines'])} lines)`)
  }
  if (parts.length > 6) lines.push(`  … +${parts.length - 6} more part(s)`)
  return lines.join('\n')
}

// Whitelist parse: forwards native `claude-code gateway ultra-rotate` flags directly; Go owns the flag semantics.
export const parseRotateArgs = (args: string): { readonly flags: readonly string[] } | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  const flags: string[] = []
  for (let i = 0; i < tokens.length; i++) {
    const token = tokens[i] ?? ''
    if (ROTATE_FLAGS.has(token)) flags.push(token)
    else if (token === '--tier' || token.startsWith('--tier=')) {
      const tier = token === '--tier' ? (tokens[++i] ?? '') : token.slice('--tier='.length)
      if (!TIERS.has(tier)) return { error: `--tier wants frontier|deep|standard, got '${tier}'` }
      flags.push('--tier', tier)
    } else return { error: `unknown option '${token}'` }
  }
  return { flags }
}

const percent = (fraction: number): string => `${Math.round(fraction * 100)}%`

export const renderRotation = (doc: JsonObject): string => {
  const quota = isObject(doc['quota']) ? doc['quota'] : {}
  const flags = arr(doc['dispatch_flags']).map(flag => str(flag)).join(' ')
  const where = str(doc['pool']) !== '' ? `pool ${str(doc['pool'])}` : str(doc['provider'])
  return (
    `ultra-rotate: ${str(doc['model'], '?')} [${str(doc['bucket'], '?')}, ${where}, tier ${str(doc['tier'], '?')}]` +
    ` → claude-code agents dispatch ${flags} -- "<brief>"\n` +
    `quota remaining: claude-3p ${percent(num(quota['claude_3p_remaining'], 1))} · ` +
    `gemini ${percent(num(quota['gemini_remaining'], 1))} · ${num(doc['candidates'])} candidates`
  )
}

const withOpsBand = async <T>(host: Host, line: string, fn: () => Promise<T>): Promise<T> => {
  host.ui.setBand(OPS_BAND, [line], 'prompt')
  try {
    return await fn()
  } finally {
    host.ui.setBand(OPS_BAND, null, 'prompt')
  }
}

export const parseVerifyArgs = (args: string): { readonly flags: readonly string[] } | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  const flags: string[] = []
  const paths: string[] = []
  for (let i = 0; i < tokens.length; i++) {
    const token = tokens[i] ?? ''
    if (token === '--all' || token === '--test') flags.push(token)
    else if (token === '--base' || token.startsWith('--base=')) {
      const ref = token === '--base' ? (tokens[++i] ?? '') : token.slice('--base='.length)
      if (!TOKEN_SAFE.test(ref)) return { error: `--base wants a git ref, got '${ref}'` }
      flags.push('--base', ref)
    } else if (token.startsWith('-')) return { error: `unknown option '${token}'` }
    else if (TOKEN_SAFE.test(token)) paths.push(token)
    else return { error: `invalid path '${token}'` }
  }
  return { flags: [...flags, ...paths] }
}

export const renderVerify = (doc: JsonObject): string => {
  const passed = bool(doc['passed'])
  const checks = arr(doc['checks']).filter(isObject)
  const lines = [
    `verify (${str(doc['scope'], 'touched')}): ${passed ? 'pass' : 'fail'}  checks=${checks.length}  files=${num(doc['files'])}  ${num(doc['duration_ms'])}ms`,
  ]
  const note = str(doc['note'])
  if (note !== '') lines.push(`  ${note}`)
  for (const c of checks) {
    const st = str(c['status'], '?').toUpperCase().padEnd(4)
    const name = str(c['name'], '?').padEnd(10)
    const summary = str(c['summary'])
    lines.push(`  ${name} ${st} ${String(num(c['duration_ms'])).padStart(5)}ms${summary !== '' ? `  ${summary}` : ''}`)
    const out = str(c['output']).trim()
    if (str(c['status']) === 'fail' && out !== '') lines.push(out)
  }
  return lines.join('\n')
}

export const parseFleetArgs = (
  args: string,
): { readonly mode: 'status' | 'sync'; readonly flags: readonly string[] } | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  let mode: 'status' | 'sync' = 'status'
  let start = 0
  if (tokens[0] === 'sync' || tokens[0] === 'status') {
    mode = tokens[0]
    start = 1
  }
  const flags: string[] = mode === 'status' ? ['--status'] : []
  const hosts: string[] = []
  for (let i = start; i < tokens.length; i++) {
    const token = tokens[i] ?? ''
    if (token === '--check' || token === '--no-pull' || token === '--no-install') flags.push(token)
    else if (token.startsWith('-')) return { error: `unknown option '${token}'` }
    else if (TOKEN_SAFE.test(token)) hosts.push(token)
    else return { error: `invalid host '${token}'` }
  }
  return { mode, flags: [...flags, ...hosts] }
}

export const renderFleet = (doc: JsonObject): string => {
  const hosts = arr(doc['hosts']).filter(isObject)
  const lines = [`HOST                 HEAD       PULL       INSTALL  PROXY      DBX              STATUS`]
  for (const h of hosts) {
    const dirty = num(h['dirty'])
    const head = dirty > 0 ? `${str(h['head'], '?')}*${dirty}` : str(h['head'], '?')
    const dbx = str(h['databricks']) || '-'
    lines.push(
      `${str(h['host'], '?').padEnd(20)} ${head.padEnd(10)} ${str(h['pull'], '-').padEnd(10)} ` +
        `${str(h['install'], '-').padEnd(8)} ${str(h['proxy'], '-').padEnd(10)} ${dbx.padEnd(16)} ` +
        `${str(h['status'], '?')} (${num(h['duration_ms'])}ms)`,
    )
    const detail = str(h['detail']).trim()
    if (str(h['status']) === 'failed' && detail !== '') lines.push(`  ${detail.replace(/\n+/g, ' | ').slice(0, 120)}`)
  }
  for (const s of arr(doc['skipped'])) if (str(s) !== '') lines.push(`skipped: ${str(s)}`)
  lines.push(`fleet ${str(doc['mode'], 'status')}: ${hosts.length} host(s) in ${num(doc['duration_ms'])}ms`)
  return lines.join('\n')
}

export const parseLaneArgs = (
  args: string,
): { readonly action: string; readonly argv: readonly string[]; readonly band?: string } | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  const action = tokens[0] ?? 'status'
  const rest = tokens.slice(1)
  if (action === 'status' || action === 'list') {
    return { action: 'status', argv: ['worktree', 'status', '--schema', '--format', 'json'] }
  }
  if (action === 'new' || action === 'create') {
    const reuse = rest.includes('--reuse')
    const words = rest.filter(t => !t.startsWith('-'))
    const slug = words[0] ?? ''
    const from = words[1] ?? ''
    if (slug === '' || !TOKEN_SAFE.test(slug) || !['', 'main', 'current'].includes(from)) {
      return { error: 'usage: /lane new <slug> <main|current> [--reuse]' }
    }
    return {
      action: 'create',
      argv: ['worktree', 'create', ...(from !== '' ? ['--from', from] : []), ...(reuse ? ['--reuse'] : []), slug, '--format', 'json'],
      band: `lane · creating ${slug} (and warming pi worker)…`,
    }
  }
  if (action === 'gate') {
    const slug = rest[0] ?? ''
    if (slug !== '' && !TOKEN_SAFE.test(slug)) return { error: `invalid lane '${slug}'` }
    return {
      action: 'gate',
      argv: ['worktree', 'gate', ...(slug !== '' ? [slug] : []), '--format', 'json'],
      band: `lane · running build+vet gate${slug !== '' ? ` on ${slug}` : ''}…`,
    }
  }
  if (action === 'land') {
    const clean = rest.includes('--clean')
    const slug = rest.find(t => !t.startsWith('-')) ?? ''
    if (slug !== '' && !TOKEN_SAFE.test(slug)) return { error: `invalid lane '${slug}'` }
    return {
      action: 'land',
      argv: ['worktree', 'land', ...(clean ? ['--clean'] : []), ...(slug !== '' ? [slug] : []), '--format', 'json'],
      band: `lane · landing merge train${slug !== '' ? ` (${slug})` : ''}…`,
    }
  }
  if (action === 'sweep' || action === 'clean') {
    const dry = rest.includes('--dry-run')
    return { action: 'sweep', argv: ['worktree', 'sweep', ...(dry ? ['--dry-run'] : []), '--format', 'json'] }
  }
  return { error: 'usage: /lane [status | new <slug> <main|current> [--reuse] | gate [<slug>] | land [<slug>] [--clean] | sweep [--dry-run]]' }
}

export const renderLane = (action: string, doc: JsonObject): string => {
  if (action === 'status') {
    const lanes = arr(doc['lanes']).filter(isObject)
    if (lanes.length === 0) return 'lanes: 0 active'
    return [
      `lanes: ${lanes.length}`,
      ...lanes.map(l => {
        const flags = [str(l['status']), ...(bool(l['dirty']) ? ['dirty'] : []), ...(bool(l['queued']) ? ['queued'] : [])].filter(Boolean)
        return `  ${str(l['name'], '?').padEnd(26)} -> ${str(l['target'], 'main').padEnd(10)} +${num(l['ahead'])} -${num(l['behind'])}  ${flags.join(' ')}`
      }),
    ].join('\n')
  }
  if (action === 'create') {
    const verb = bool(doc['reused']) ? 'reused' : 'created'
    return `${verb} lane ${str(doc['name'], '?')}  path=${str(doc['path'])}  branch=${str(doc['branch'])}  lands on=${str(doc['target'])}`
  }
  if (action === 'gate') {
    const ok = bool(doc['passed'])
    const head = `gate ${str(doc['lane']) || str(doc['dir'])}: ${ok ? 'pass' : `fail (exit ${num(doc['exit_code'])})`} (${num(doc['duration_ms'])}ms)`
    const out = str(doc['output']).trim()
    return !ok && out !== '' ? `${head}\n${out}` : head
  }
  if (action === 'land') {
    const landed = arr(doc['landed']).filter(isObject)
    const ejected = arr(doc['ejected']).filter(isObject)
    const waiting = arr(doc['waiting'])
    const lines = [`landed ${landed.length}, ejected ${ejected.length}, waiting ${waiting.length}`]
    for (const r of landed) lines.push(`  landed  ${str(r['lane'])} ${str(r['tip_oid'])}`)
    for (const r of ejected) lines.push(`  ejected ${str(r['lane'])} (${str(r['reason'])})`)
    const review = isObject(doc['review']) ? doc['review'] : {}
    if (bool(review['ready'])) lines.push(`  ready to review in ${str(review['path'])} on branch ${str(review['branch'])}`)
    else if (str(review['command']) !== '') lines.push(`  not checked out (${str(review['reason'])}); to review: ${str(review['command'])}`)
    return lines.join('\n')
  }
  const removed = arr(doc['removed']).length
  const branches = arr(doc['branches']).length
  const skipped = arr(doc['skipped']).length
  return `${bool(doc['dry_run']) ? 'would remove' : 'removed'} ${removed} worktree(s), ${branches} branch(es); kept ${skipped}`
}

// Strips fenced code blocks and inline backtick spans before scanning for `@slice:` / `@impact:` tokens.
const stripCodeSpans = (text: string): string =>
  text.replace(/```[\s\S]*?```/g, ' ').replace(/`[^`\n]+`/g, ' ')

export const findGraphTokens = (text: string): readonly { readonly kind: 'slice' | 'impact'; readonly target: string }[] => {
  if (!text.includes('@slice:') && !text.includes('@impact:')) return []
  const cleaned = stripCodeSpans(text)
  const seen = new Set<string>()
  const out: { readonly kind: 'slice' | 'impact'; readonly target: string }[] = []
  const re = /(?:^|\s)@(slice|impact):([A-Za-z0-9_./:#-]+)(?=\s|$|[.,;?!])/g
  for (const match of cleaned.matchAll(re)) {
    const kind = match[1] === 'impact' ? 'impact' : 'slice'
    const target = match[2] ?? ''
    const key = `${kind}:${target}`
    if (target === '' || seen.has(key)) continue
    seen.add(key)
    out.push({ kind, target })
    if (out.length >= MAX_GRAPH_EXPANSIONS) break
  }
  return out
}

const DAG_SECTION_ID = 'harness-mods:dag'
const GOROUTINES_MCP_TOOL = 'mcp__harness-mods__run_goroutines'

// Selective system-prompt section via prompt.compose (scope: session): skipped on bare/analysis or loops without run_goroutines.
const dagSectionComposer: PromptComposer = req => {
  if (req.traits.includes('bare') || req.traits.includes('analysis')) return null
  if (req.tools.length > 0 && !req.tools.includes(GOROUTINES_MCP_TOOL)) return null
  const compact = req.traits.includes('lean') || req.traits.includes('teammate')
  return { id: DAG_SECTION_ID, text: compact ? DAG_COMPACT_PLAYBOOK : DAG_SESSION_PLAYBOOK }
}

// Attaches @slice:/@impact: expansions (batched into one graph slice call) and <dag-enforced> via invisible prompt.submit context[].
const graphSubmitContext = (host: Host, tracker: DagController): SubmitContext => async ({ text }) => {
  const cx = classifyDagComplexity(text)
  const matched = matchPromptPatterns(text)
  tracker.onPromptComplexity(cx, matched)
  const parts: string[] = []
  const tokens = findGraphTokens(text)
  if (tokens.length > 0) {
    const bin = await cliBinary(host)
    const sliceTargets = tokens.filter(t => t.kind === 'slice').map(t => t.target)
    const impactTargets = tokens.filter(t => t.kind === 'impact').map(t => t.target)
    const runs: Promise<string | null>[] = []
    if (sliceTargets.length > 0) {
      runs.push(
        host.process
          .run([bin, 'graph', 'slice', '--no-callers', '--max-lines', '80', ...sliceTargets], { timeoutMs: EXPAND_TIMEOUT_MS })
          .then(ran => {
            if (ran.exitCode !== 0) return null
            const body = ran.stdout.trim()
            if (body === '' || body === 'none') return null
            const clipped = body.length > MAX_EXPANSION_CHARS * 2 ? `${body.slice(0, MAX_EXPANSION_CHARS * 2)}\n…[truncated]` : body
            return `### @slice:${sliceTargets.join(' ')}\n${clipped}`
          })
          .catch(() => null),
      )
    }
    for (const target of impactTargets) {
      runs.push(
        host.process
          .run([bin, 'graph', 'impact', target], { timeoutMs: EXPAND_TIMEOUT_MS })
          .then(ran => {
            if (ran.exitCode !== 0) return null
            const body = ran.stdout.trim()
            if (body === '' || body === 'none') return null
            const clipped = body.length > MAX_EXPANSION_CHARS ? `${body.slice(0, MAX_EXPANSION_CHARS)}\n…[truncated]` : body
            return `### @impact:${target}\n${clipped}`
          })
          .catch(() => null),
      )
    }
    const kept = (await Promise.all(runs)).filter((b): b is string => b !== null)
    if (kept.length > 0) {
      host.ui.notify(`expanded ${tokens.length} codegraph token(s)`)
      parts.push(`<codegraph-context>\n${kept.join('\n\n')}\n</codegraph-context>`)
    }
  }
  if (cx.tier !== 'low' && !text.includes('<dag-enforced') && !text.includes('<dag-execution')) {
    const why = cx.reasons.length > 0 ? cx.reasons.join(', ') : `score=${cx.score}`
    const recipes = matched.length > 0 ? `\nRecommended for this prompt: ${matched.join(' | ')}` : ''
    parts.push(
      `<dag-enforced tier="${cx.tier}" mode="${tracker.mode()}">\n` +
        `1-thread main DAG ready (${why}): execute independent reads, searches, slices, checks, and disjoint-file tasks concurrently in this single thread via ${GOROUTINES_MCP_TOOL} (zero subagent overhead; or ctx_batch / run_script). Escalate to claude-code graph split worktree lanes, workflow run, or agents dispatch --mode goroutines only for multi-package edits or cross-model sweeps.\n` +
        `${DAG_PATTERN_HINT}${recipes}\n` +
        `</dag-enforced>`,
    )
  }
  return parts.length === 0 ? undefined : parts
}

const installHostDagFlow = (host: Host): Disposable => {
  const tracker = dagTracker(host)
  const section = host.prompt.addSection?.(dagSectionComposer)
  const dag = host.commands.register(
    {
      name: 'dag',
      description: 'In-flight DAG calls, built-in concurrency patterns, complexity mode, and DAG previews',
      argumentHint: '[status | patterns | mode [strict|advisory] | plan <file> | workflow [<skill>] | split <path>...]',
    },
    async args => {
      const parsed = parseDagArgs(args)
      if ('error' in parsed) return { text: `dag: ${parsed.error}` }
      if (parsed.action === 'status') return { text: tracker.status() }
      if (parsed.action === 'patterns') return { text: renderPatternCatalog() }
      if (parsed.action === 'mode') {
        if (parsed.value !== undefined) tracker.setMode(parsed.value)
        return { text: `dag enforcement mode: ${tracker.mode()}` }
      }
      const action = parsed.action
      const run = () => runDocument(host, parsed.argv, DAG_SCHEMAS, { timeoutMs: OPS_TIMEOUT_MS })
      const doc = parsed.band !== undefined ? await withOpsBand(host, parsed.band, run) : await run()
      return { text: doc.ok ? renderDagPreview(action, doc.value) : `dag: ${doc.error}` }
    },
  )
  const rotate = host.commands.register(
    {
      name: 'ultra-rotate',
      description: 'Next Ultra Claude 3p / Databricks / Gemini rotation pick',
      argumentHint: '[--dry-run] [--tier frontier|deep|standard] [--no-databricks] [--gemini-api]',
    },
    async args => {
      const parsed = parseRotateArgs(args)
      if ('error' in parsed) return { text: `ultra-rotate: ${parsed.error}` }
      const doc = await runDocument(host, ['gateway', 'ultra-rotate', ...parsed.flags, '--format', 'json'], ULTRA_SCHEMAS)
      return { text: doc.ok ? renderRotation(doc.value) : `ultra-rotate: ${doc.error}` }
    },
  )
  const verify = host.commands.register(
    {
      name: 'verify-changes',
      description: 'Run touched-scope gofmt, build, vet, graph, caps, markdown, and mods checks concurrently',
      argumentHint: '[--all] [--test] [--base <ref>] [<path>...]',
    },
    async args => {
      const parsed = parseVerifyArgs(args)
      if ('error' in parsed) return { text: `verify-changes: ${parsed.error}` }
      const doc = await withOpsBand(host, 'verify-changes · running parallel readiness gate…', () =>
        runDocument(host, ['review', 'verify', ...parsed.flags, '--format', 'json'], OPS_SCHEMAS, {
          allowNonZeroExit: true,
          timeoutMs: OPS_TIMEOUT_MS,
        }),
      )
      return { text: doc.ok ? renderVerify(doc.value) : `verify-changes: ${doc.error}` }
    },
  )
  const fleet = host.commands.register(
    {
      name: 'fleet',
      description: 'Inspect tailnet hosts (default) or sync/install/check across hosts',
      argumentHint: '[status|sync] [--check] [--no-install] [<host>...]',
    },
    async args => {
      const parsed = parseFleetArgs(args)
      if ('error' in parsed) return { text: `fleet: ${parsed.error}` }
      const label = parsed.mode === 'sync' ? 'fleet · syncing tailnet hosts…' : 'fleet · checking tailnet hosts…'
      const doc = await withOpsBand(host, label, () =>
        runDocument(host, ['remote', 'sync', ...parsed.flags, '--format', 'json'], OPS_SCHEMAS, {
          allowNonZeroExit: true,
          timeoutMs: OPS_TIMEOUT_MS,
        }),
      )
      return { text: doc.ok ? renderFleet(doc.value) : `fleet: ${doc.error}` }
    },
  )
  const laneCmd = host.commands.register(
    {
      name: 'lane',
      description: 'Manage worktree lanes: status, new (with warm Pi), gate, land, sweep',
      argumentHint: '[status | new <slug> | gate [<slug>] | land [<slug>] [--clean] | sweep]',
    },
    async args => {
      const parsed = parseLaneArgs(args)
      if ('error' in parsed) return { text: `lane: ${parsed.error}` }
      const run = () =>
        runDocument(host, parsed.argv, OPS_SCHEMAS, { allowNonZeroExit: true, timeoutMs: OPS_TIMEOUT_MS })
      const doc = parsed.band !== undefined ? await withOpsBand(host, parsed.band, run) : await run()
      return { text: doc.ok ? renderLane(parsed.action, doc.value) : `lane: ${doc.error}` }
    },
  )
  const expand = host.prompt.onSubmitContext?.(graphSubmitContext(host, tracker))
  const compact = host.ui.compactToolUses(compactCall)
  return disposeAll([
    tracker,
    dag,
    rotate,
    verify,
    fleet,
    laneCmd,
    compact,
    ...(expand !== undefined ? [expand] : []),
    ...(section !== undefined ? [section] : []),
  ])
}

// Dual-runtime entry: runs on Claude Code Host (via harness-mods) and standalone Pi (`pi -e mods/dag-flow/index.ts`).
function dagFlow(host: Host): Disposable
function dagFlow(pi: ExtensionAPI): void
function dagFlow(hostOrPi: Host | ExtensionAPI): Disposable | void {
  if (isPiExtensionAPI(hostOrPi)) {
    installPiDagFlow(hostOrPi)
    return
  }
  return installHostDagFlow(hostOrPi)
}

export default dagFlow
