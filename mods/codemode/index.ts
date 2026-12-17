// codemode: the goroutines tools, `run_script`, and `/codemode on|off` at any time.

import { renderFleet, renderLane, renderVerify } from '../dag-flow/index'
import {
  arr,
  bool,
  disposeAll,
  DEFAULT_TIMEOUT_MS,
  errorText,
  hookdBinary,
  isObject,
  num,
  runDocument,
  str,
  type Disposable,
  type Host,
  type JsonObject,
  type Mod,
  type Result,
  type ToolRewrite,
} from '../shared/host'
import { GOROUTINES_DESCRIPTION, GOROUTINES_OUTPUT_BYTES, GOROUTINES_TASK_SCHEMA } from '../shared/pi_tools'

const REQUEST_SCHEMA = 1
const RESULT_SCHEMAS = [1] as const
const TOOL_NAME = 'run_script'
export const GOROUTINES_TOOL_NAME = 'run_goroutines'
export const SLICE_TOOL_NAME = 'graph_slice'
export const CTX_SEARCH_TOOL_NAME = 'ctx_search'
export const CTX_BATCH_TOOL_NAME = 'ctx_batch'
export const VERIFY_TOOL_NAME = 'verify_changes'
export const FLEET_TOOL_NAME = 'fleet_sync'
export const LANE_TOOL_NAME = 'worktree_lane'
const DEFAULT_SCRIPT_TIMEOUT_MS = 120_000
const MAX_SCRIPT_TIMEOUT_MS = 600_000

export type Language = 'bash' | 'sh' | 'python' | 'javascript' | 'go'

const LANGUAGES: readonly Language[] = ['bash', 'sh', 'python', 'javascript', 'go']

// Same spellings as shellwrap.CodeModeOn, which the rtk shim and .hookd read from the same variable.
export const isCodeModeOn = (value: string | undefined): boolean => ['on', '1', 'true'].includes((value ?? '').trim().toLowerCase())

export type ScriptRequest = {
  readonly schema: typeof REQUEST_SCHEMA
  readonly session: string
  readonly language: Language
  readonly script: string
  readonly cwd?: string
  readonly read_only?: boolean
  readonly timeout_ms: number
}

export type ScriptResult = {
  readonly exitCode: number
  readonly stdout: string
  readonly stderr: string
  readonly truncated: boolean
  readonly durationMs: number
  readonly formatted: readonly string[]
  readonly lint: readonly string[]
}

export const TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  required: ['script'],
  properties: {
    language: { type: 'string', enum: LANGUAGES, default: 'bash', description: 'Interpreter for the script' },
    script: { type: 'string', description: 'Script source; call tools as ordinary commands and print what you need' },
    cwd: { type: 'string', description: 'Optional working directory for relative paths and scripts' },
    read_only: { type: 'boolean', description: 'True when the script makes no file edits (skips post-run format/lint scan)' },
    timeout_ms: { type: 'integer', minimum: 1, maximum: MAX_SCRIPT_TIMEOUT_MS, description: 'Wall-clock limit' },
  },
}

// Validate the model's tool input into a request; anything off-schema is refused with a reason it can act on.
export const requestOf = (input: unknown, session: string): Result<ScriptRequest> => {
  if (!isObject(input)) return { ok: false, error: `${TOOL_NAME}: input must be an object` }
  const script = str(input['script'])
  if (script.trim() === '') return { ok: false, error: `${TOOL_NAME}: script is empty` }
  const language = str(input['language'], 'bash')
  if (!(LANGUAGES as readonly string[]).includes(language)) {
    return { ok: false, error: `${TOOL_NAME}: language must be one of ${LANGUAGES.join(', ')}` }
  }
  const asked = num(input['timeout_ms'], DEFAULT_SCRIPT_TIMEOUT_MS)
  const timeout = Math.min(Math.max(1, Math.floor(asked)), MAX_SCRIPT_TIMEOUT_MS)
  const readOnly = bool(input['read_only'])
  const cwd = str(input['cwd']).trim()
  return {
    ok: true,
    value: {
      schema: REQUEST_SCHEMA,
      session,
      language: language as Language,
      script,
      ...(cwd !== '' ? { cwd } : {}),
      ...(readOnly ? { read_only: true } : {}),
      timeout_ms: timeout,
    },
  }
}

const strList = (v: unknown): readonly string[] =>
  Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string' && x.length > 0) : []

export const resultOf = (doc: JsonObject): ScriptResult => ({
  exitCode: num(doc['exit_code'], -1),
  stdout: str(doc['stdout']),
  stderr: str(doc['stderr']),
  truncated: bool(doc['truncated']),
  durationMs: num(doc['duration_ms']),
  formatted: strList(doc['formatted']),
  lint: strList(doc['lint']),
})

export const formatResult = (r: ScriptResult): string => {
  const parts: string[] = []
  if (r.stdout) parts.push(r.stdout.trimEnd())
  if (r.stderr) parts.push(`[stderr]\n${r.stderr.trimEnd()}`)
  if (r.formatted.length > 0) parts.push(`[formatted] ${r.formatted.join(', ')}`)
  if (r.lint.length > 0) parts.push(`[lint]\n${r.lint.join('\n')}`)
  const tail = [`exit ${r.exitCode}`]
  if (r.durationMs > 0) tail.push(`${r.durationMs}ms`)
  if (r.truncated) tail.push('output truncated')
  parts.push(`[${tail.join(', ')}]`)
  return parts.join('\n')
}

const sessionCwd = async (host: Host): Promise<string | undefined> => {
  if (typeof host.session?.snapshot !== 'function') return undefined
  try {
    const cwd = str((await host.session.snapshot()).cwd).trim()
    return cwd !== '' ? cwd : undefined
  } catch {
    return undefined
  }
}

export const execute = async (host: Host, request: ScriptRequest): Promise<Result<ScriptResult>> => {
  const cwd = request.cwd ?? (await sessionCwd(host))
  const payload = cwd !== undefined && request.cwd === undefined ? { ...request, cwd } : request
  const doc = await runDocument(host, ['agents', 'codemode', '--exec', '--format', 'json'], RESULT_SCHEMAS, {
    stdin: JSON.stringify(payload),
    ...(cwd !== undefined ? { cwd } : {}),
    timeoutMs: request.timeout_ms + 10_000,
  })
  return doc.ok ? { ok: true, value: resultOf(doc.value) } : doc
}

export const GOROUTINES_TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  properties: {
    description: { type: 'string', description: "Short label for the run (3-5 words), shown in the run's status line" },
    cwd: { type: 'string', description: 'Optional working directory for relative paths and scripts' },
    concurrency: { type: 'integer', minimum: 1, maximum: 64, description: 'Max concurrent goroutines (default 8)' },
    max_concurrency: { type: 'integer', minimum: 1, maximum: 64, description: 'Optional adaptive concurrency ceiling' },
    policy: {
      type: 'string',
      enum: ['all', 'fail_fast', 'best_effort'],
      description: 'Failure policy across tasks (default all)',
    },
    timeout_ms: { type: 'integer', minimum: 1, maximum: MAX_SCRIPT_TIMEOUT_MS, description: 'Wall-clock limit' },
    max_output_bytes: { type: 'integer', minimum: -1, description: GOROUTINES_OUTPUT_BYTES },
    pool_limits: { type: 'object', description: 'Optional per-pool concurrency caps (cpu, io, proc, llm)' },
    detach: { type: 'boolean', description: 'Run asynchronously in background and return future_id immediately' },
    await_id: { type: 'string', description: 'Await a previously detached future_id and return its result' },
    tasks: {
      type: 'array',
      description: 'Tasks run as goroutines, each with one of script, call, slice, read, grep, glob, select or prompt',
      items: GOROUTINES_TASK_SCHEMA,
    },
  },
}

export const goroutinesRequestOf = (input: unknown): Result<{ readonly body: JsonObject; readonly timeoutMs: number }> => {
  if (!isObject(input)) return { ok: false, error: `${GOROUTINES_TOOL_NAME}: input must be an object` }
  const tasks = arr(input['tasks']).filter(isObject)
  const awaitId = str(input['await_id']).trim()
  if (tasks.length === 0 && awaitId === '') return { ok: false, error: `${GOROUTINES_TOOL_NAME}: provide tasks or await_id` }
  const asked = num(input['timeout_ms'], DEFAULT_SCRIPT_TIMEOUT_MS)
  const timeoutMs = Math.min(Math.max(1, Math.floor(asked)), MAX_SCRIPT_TIMEOUT_MS)
  return { ok: true, value: { body: input, timeoutMs } }
}

const formatTaskOutput = (out: unknown): string => {
  if (out === undefined || out === null) return ''
  if (isObject(out) && typeof out['stdout'] === 'string') {
    const stdout = str(out['stdout']).trimEnd()
    const stderr = str(out['stderr']).trimEnd()
    return [stdout, stderr !== '' ? `[stderr] ${stderr}` : ''].filter(Boolean).join('\n')
  }
  if (isObject(out) && typeof out['content'] === 'string') {
    return `${str(out['path'])} (${num(out['lines'])} lines, truncated=${bool(out['truncated'])})\n${str(out['content'])}`
  }
  if (isObject(out)) {
    for (const field of ['matches', 'files'] as const) {
      if (Array.isArray(out[field])) {
        const list = strList(out[field])
        const head = `count=${num(out['count'])}${out['truncated'] !== undefined ? ` truncated=${bool(out['truncated'])}` : ''}`
        return list.length > 0 ? `${head}\n${list.join('\n')}` : head
      }
    }
  }
  return JSON.stringify(out)
}

export const formatGoroutinesDoc = (doc: JsonObject): string => {
  const tasks = arr(doc['tasks']).filter(isObject)
  const formatted = strList(doc['formatted'])
  const lint = strList(doc['lint'])
  const head = [`goroutines: status=${str(doc['status'], 'unknown')} tasks=${tasks.length} duration_ms=${num(doc['duration_ms'])}`]
  const desc = str(doc['description'])
  if (desc !== '') head.push(`description=${JSON.stringify(desc)}`)
  if (num(doc['scaled']) > 0 && num(doc['limit_max']) > 0) head.push(`limit=${num(doc['limit_final'])}/${num(doc['limit_max'])}`)
  const futureId = str(doc['future_id'])
  if (futureId !== '') head.push(`future_id=${futureId}`)
  const metrics = isObject(doc['metrics']) ? doc['metrics'] : undefined
  if (metrics !== undefined && tasks.length > 1) {
    head.push(`parallelism=${num(metrics['parallelism']).toFixed(2)}x crit_ms=${num(metrics['critical_path_ms'])}`)
  }
  if (formatted.length > 0) head.push(`formatted=${formatted.join(',')}`)
  const lines: string[] = [head.join(' ')]
  for (const t of tasks) {
    const attempts = num(t['attempts'], 1)
    const attemptTag = attempts > 1 ? ` attempts=${attempts}` : ''
    lines.push(`--- [${str(t['key'])}] status=${str(t['status'])}${attemptTag} (${num(t['duration_ms'])}ms) ---`)
    const err = str(t['error'])
    if (err !== '') lines.push(`error: ${err}`)
    const rendered = formatTaskOutput(t['output'])
    if (rendered !== '') lines.push(rendered)
  }
  if (lint.length > 0) lines.push(`[lint]\n${lint.join('\n')}`)
  return lines.join('\n')
}

export const executeGoroutines = async (
  host: Host,
  body: JsonObject,
  timeoutMs: number,
): Promise<Result<string>> => {
  const explicitCwd = str(body['cwd']).trim()
  const cwd = explicitCwd !== '' ? explicitCwd : await sessionCwd(host)
  const payload = cwd !== undefined && explicitCwd === '' ? { ...body, cwd } : body
  const doc = await runDocument(host, ['agents', 'codemode', '--goroutines', '-'], RESULT_SCHEMAS, {
    stdin: JSON.stringify(payload),
    ...(cwd !== undefined ? { cwd } : {}),
    timeoutMs: timeoutMs + 10_000,
    allowNonZeroExit: true,
  })
  return doc.ok ? { ok: true, value: formatGoroutinesDoc(doc.value) } : doc
}

export const SLICE_TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  properties: {
    targets: {
      type: 'array',
      items: { type: 'string' },
      description: 'File:line (a.py:625, a.go:120-140, a.py#L625, a.py#Sym), file path, symbol names, or path scopes when grep is set',
    },
    grep: {
      type: 'string',
      description: 'Search pattern whose matching enclosing declarations are sliced in one call',
    },
    fixed_strings: { type: 'boolean', description: 'Treat grep pattern as a literal string' },
    callers: {
      type: 'integer',
      minimum: 0,
      maximum: 50,
      description: 'Maximum direct callers per symbol (default 5, 0 disables)',
    },
    no_callers: { type: 'boolean', description: 'Omit direct caller spans' },
    max_lines: {
      type: 'integer',
      minimum: -1,
      maximum: 2000,
      description: 'Maximum lines per sliced body (default 160, -1 unbounded)',
    },
    tests: { type: 'boolean', description: 'Include test symbols and test callers' },
  },
}

const sliceArgsOf = (input: unknown): Result<readonly string[]> => {
  if (!isObject(input)) return { ok: false, error: `${SLICE_TOOL_NAME}: input must be an object` }
  const targets = strList(input['targets']).map(t => t.trim()).filter(t => t !== '')
  const grep = str(input['grep']).trim()
  if (targets.length === 0 && grep === '') {
    return { ok: false, error: `${SLICE_TOOL_NAME}: provide targets or grep` }
  }
  const argv: string[] = ['graph', 'slice', '--format', 'json']
  if (grep !== '') {
    argv.push('--grep', grep)
    if (bool(input['fixed_strings'])) argv.push('--fixed-strings')
  }
  if (bool(input['no_callers'])) {
    argv.push('--no-callers')
  } else if (typeof input['callers'] === 'number' && Number.isFinite(input['callers'])) {
    const callers = Math.max(0, Math.floor(input['callers']))
    argv.push('--callers', String(callers))
  }
  if (typeof input['max_lines'] === 'number' && Number.isFinite(input['max_lines'])) {
    const ml = Math.floor(input['max_lines'])
    argv.push('--max-lines', String(ml < 0 ? 0 : ml))
  }
  if (bool(input['tests'])) argv.push('--tests')
  argv.push(...targets)
  return { ok: true, value: argv }
}

const formatSliceDoc = (doc: JsonObject): string => {
  const out: string[] = []
  for (const item of arr(doc['slices'])) {
    if (!isObject(item)) continue
    const path = str(item['path'])
    const span = isObject(item['slice_span']) ? item['slice_span'] : {}
    const decl = isObject(item['decl_span']) ? item['decl_span'] : {}
    const symKind = str(item['sym_kind'])
    const label = [symKind, str(item['symbol']) || str(item['name'])].filter(Boolean).join(' ')
    out.push(`=== ${path}:${num(span['start_line'])}-${num(span['end_line'])}  ${label} ===`)
    const parent = str(item['parent'])
    if (parent !== '') out.push(`parent: ${parent}`)
    if (bool(item['truncated'])) {
      out.push(
        `[truncated: showing L${num(span['start_line'])}-${num(span['end_line'])} of decl L${num(decl['start_line'])}-${num(decl['end_line'])}]`,
      )
    }
    const body = str(item['body'])
    if (body !== '') out.push(body)
    const callers = arr(item['callers']).filter(isObject)
    if (callers.length > 0) {
      out.push(`callers (${callers.length}):`)
      for (const c of callers) {
        const cspan = isObject(c['decl_span']) ? c['decl_span'] : {}
        const snip = str(c['snippet'])
        const base = `  ${str(c['symbol'])} (${str(cspan['path'])}:${num(cspan['start_line'])}-${num(cspan['end_line'])}) at L${num(c['line'])} [${str(c['tier'])}]`
        out.push(snip !== '' ? `${base}: ${snip}` : base)
      }
    }
  }
  for (const u of strList(doc['unresolved'])) out.push(`unresolved: ${u}`)
  for (const n of strList(doc['notes'])) out.push(`note: ${n}`)
  return out.length > 0 ? out.join('\n') : 'none'
}

export const CTX_SEARCH_TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  properties: {
    queries: { type: 'array', items: { type: 'string' }, description: 'Search queries matched via Porter BM25 + Trigram RRF' },
    query: { type: 'string', description: 'Single search query shorthand' },
    paths: { type: 'array', items: { type: 'string' }, description: 'Files, directories, or URLs to JIT-index and search' },
    path: { type: 'string', description: 'Single target path or URL shorthand' },
    depth: { type: 'integer', minimum: 0, maximum: 5, description: 'Directory scan depth (default 2)' },
    scope: { type: 'string', enum: ['worktree', 'session', 'all'], description: 'Search scope when paths are omitted' },
    limit: { type: 'integer', minimum: 1, maximum: 25, description: 'Maximum snippets returned (default 5)' },
    offset: { type: 'integer', minimum: 0, description: 'Result offset' },
    reverse: { type: 'boolean', description: 'Tail-first ordering for logs and traces' },
  },
}

export const CTX_BATCH_TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  required: ['commands'],
  properties: {
    commands: { type: 'array', items: { type: 'string' }, description: 'Shell commands to run concurrently and index' },
    queries: { type: 'array', items: { type: 'string' }, description: 'Optional RRF queries to filter combined output' },
    serial: { type: 'boolean', description: 'Run commands sequentially instead of in parallel' },
    limit: { type: 'integer', minimum: 1, maximum: 25, description: 'Max matched chunks when queries are provided' },
  },
}

const ctxSearchArgsOf = (input: unknown): Result<readonly string[]> => {
  if (!isObject(input)) return { ok: false, error: `${CTX_SEARCH_TOOL_NAME}: input must be an object` }
  const queries = [...strList(input['queries']), str(input['query'])].map(q => q.trim()).filter(Boolean)
  if (queries.length === 0) return { ok: false, error: `${CTX_SEARCH_TOOL_NAME}: provide queries or query` }
  const paths = [...strList(input['paths']), str(input['path'])].map(p => p.trim()).filter(Boolean)
  const argv: string[] = ['ctx', 'search', '--format', 'json']
  for (const p of paths) argv.push('--path', p)
  if (typeof input['depth'] === 'number' && Number.isFinite(input['depth'])) {
    argv.push('--depth', String(Math.max(0, Math.floor(input['depth']))))
  }
  const scope = str(input['scope']).trim()
  if (scope !== '') argv.push('--scope', scope)
  if (typeof input['limit'] === 'number' && Number.isFinite(input['limit'])) {
    argv.push('--limit', String(Math.max(1, Math.floor(input['limit']))))
  }
  if (typeof input['offset'] === 'number' && Number.isFinite(input['offset'])) {
    argv.push('--offset', String(Math.max(0, Math.floor(input['offset']))))
  }
  if (bool(input['reverse'])) argv.push('--reverse')
  argv.push('--', ...queries)
  return { ok: true, value: argv }
}

const formatCtxSearchDoc = (doc: JsonObject): string => {
  const hits = arr(doc['hits']).filter(isObject)
  const out: string[] = [
    `ctx_search: ${num(doc['returned'])}/${num(doc['total_matches'])} hits | scope=${str(doc['scope'], 'worktree')}`,
  ]
  if (hits.length === 0) {
    out.push('no matching chunks')
    return out.join('\n')
  }
  for (let i = 0; i < hits.length; i++) {
    const h = hits[i]!
    out.push(`\n### ${i + 1}. ${str(h['path'])}:${num(h['start_line'])}-${num(h['end_line'])} [${str(h['context'])}] (rrf=${num(h['rrf_score'])})`)
    out.push(str(h['snippet']))
  }
  return out.join('\n')
}

const ctxBatchArgsOf = (input: unknown): Result<readonly string[]> => {
  if (!isObject(input)) return { ok: false, error: `${CTX_BATCH_TOOL_NAME}: input must be an object` }
  const cmds = strList(input['commands']).map(c => c.trim()).filter(Boolean)
  if (cmds.length === 0) return { ok: false, error: `${CTX_BATCH_TOOL_NAME}: provide commands` }
  const argv: string[] = ['ctx', 'batch', '--format', 'json']
  for (const q of strList(input['queries']).map(s => s.trim()).filter(Boolean)) argv.push('--query', q)
  if (bool(input['serial'])) argv.push('--serial')
  if (typeof input['limit'] === 'number' && Number.isFinite(input['limit'])) {
    argv.push('--limit', String(Math.max(1, Math.floor(input['limit']))))
  }
  argv.push('--', ...cmds)
  return { ok: true, value: argv }
}

const formatCtxBatchDoc = (doc: JsonObject): string =>
  `[ctx_batch: ${num(doc['commands_run'])} cmds (${num(doc['failed'])} failed), ${num(doc['raw_bytes'])}B -> ${num(doc['returned_bytes'])}B, indexed=${str(doc['path'])}]\n${str(doc['content'])}`

export const VERIFY_TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  properties: {
    paths: { type: 'array', items: { type: 'string' }, description: 'Optional repo paths instead of git diff' },
    base: { type: 'string', description: 'Base git ref for touched discovery (default main)' },
    all: { type: 'boolean', description: 'Check entire repo instead of touched files' },
    test: { type: 'boolean', description: 'Also run go test -race on touched packages' },
  },
}

export const FLEET_TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  properties: {
    hosts: { type: 'array', items: { type: 'string' }, description: 'Tailnet host names/prefixes (empty = auto)' },
    sync: { type: 'boolean', description: 'True to pull+install; false/omitted runs read-only status' },
    no_pull: { type: 'boolean', description: 'Skip git pull --ff-only when sync=true' },
    no_install: { type: 'boolean', description: 'Skip make install when sync=true' },
    check_dbx: { type: 'boolean', description: 'Run databricks check --no-discover --no-import' },
  },
}

export const LANE_TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  required: ['action'],
  properties: {
    action: { type: 'string', enum: ['status', 'create', 'gate', 'land', 'sweep'], description: 'Lane action' },
    lane: { type: 'string', description: 'Lane slug (required for create; optional for gate/land)' },
    from: {
      type: 'string',
      enum: ['main', 'current'],
      description: 'create: where the new real branch starts. Ask the user; never choose for them',
    },
    base: { type: 'string', description: 'create: existing branch a run works under and lands on, instead of from' },
    reuse: { type: 'boolean', description: 'Reuse an existing clean lane on create' },
    message: { type: 'string', description: 'Commit message before landing' },
    clean: { type: 'boolean', description: 'Remove landed lanes immediately on land' },
    gate_cmd: { type: 'string', description: 'Custom gate command for gate/land' },
    dry_run: { type: 'boolean', description: 'Preview removals on sweep' },
  },
}

const verifyArgsOf = (input: unknown): Result<readonly string[]> => {
  if (!isObject(input)) return { ok: false, error: `${VERIFY_TOOL_NAME}: input must be an object` }
  const argv: string[] = ['review', 'verify', '--format', 'json']
  if (str(input['base']).trim() !== '') argv.push('--base', str(input['base']).trim())
  if (bool(input['all'])) argv.push('--all')
  if (bool(input['test'])) argv.push('--test')
  argv.push(...strList(input['paths']).map(p => p.trim()).filter(Boolean))
  return { ok: true, value: argv }
}

const fleetArgsOf = (input: unknown): Result<readonly string[]> => {
  if (!isObject(input)) return { ok: false, error: `${FLEET_TOOL_NAME}: input must be an object` }
  const argv: string[] = ['remote', 'sync', '--format', 'json']
  if (!bool(input['sync'])) argv.push('--status')
  if (bool(input['no_pull'])) argv.push('--no-pull')
  if (bool(input['no_install'])) argv.push('--no-install')
  if (bool(input['check_dbx'])) argv.push('--check')
  argv.push(...strList(input['hosts']).map(h => h.trim()).filter(Boolean))
  return { ok: true, value: argv }
}

const laneArgsOf = (input: unknown): Result<readonly string[]> => {
  if (!isObject(input)) return { ok: false, error: `${LANE_TOOL_NAME}: input must be an object` }
  const action = str(input['action']).trim()
  const slug = str(input['lane']).trim()
  if (action === 'status') return { ok: true, value: ['worktree', 'status', '--schema', '--format', 'json'] }
  if (action === 'create') {
    if (slug === '') return { ok: false, error: `${LANE_TOOL_NAME}: create requires lane` }
    const argv = ['worktree', 'create', '--format', 'json']
    if (str(input['from']).trim() !== '') argv.push('--from', str(input['from']).trim())
    if (str(input['base']).trim() !== '') argv.push('--base', str(input['base']).trim())
    if (bool(input['reuse'])) argv.push('--reuse')
    argv.push(slug)
    return { ok: true, value: argv }
  }
  if (action === 'gate') {
    const argv = ['worktree', 'gate', '--format', 'json']
    if (str(input['gate_cmd']).trim() !== '') argv.push('--gate-cmd', str(input['gate_cmd']).trim())
    if (slug !== '') argv.push(slug)
    return { ok: true, value: argv }
  }
  if (action === 'land') {
    const argv = ['worktree', 'land', '--format', 'json']
    if (bool(input['clean'])) argv.push('--clean')
    if (str(input['gate_cmd']).trim() !== '') argv.push('--gate-cmd', str(input['gate_cmd']).trim())
    if (str(input['message']).trim() !== '') argv.push('-m', str(input['message']).trim())
    if (slug !== '') argv.push(slug)
    return { ok: true, value: argv }
  }
  if (action === 'sweep') {
    const argv = ['worktree', 'sweep', '--format', 'json']
    if (bool(input['dry_run'])) argv.push('--dry-run')
    return { ok: true, value: argv }
  }
  return { ok: false, error: `${LANE_TOOL_NAME}: unknown action '${action}'` }
}

const describeMode = (on: boolean): string =>
  on ? 'codemode: on (exact shell output, rtk off)' : 'codemode: off (rtk shortens shell output)'

// Answers `/codemode [on|off|status]`; commands started after a switch inherit CODEMODE, so rtk follows at once.
export const runCodemode = async (host: Host, args: string): Promise<string> => {
  const want = args.trim().toLowerCase()
  if (want === 'on' || want === 'off') {
    const deny = await host.env.setCodeMode(want)
    return deny === undefined ? describeMode(want === 'on') : `codemode: not switched (${deny})`
  }
  if (want !== '' && want !== 'status') return 'usage: /codemode [on|off|status]'
  return describeMode(isCodeModeOn(await host.env.get('CODEMODE')))
}

const isCompactEnabled = (raw: string | undefined): boolean => {
  const v = (raw ?? '').trim().toLowerCase()
  return v !== '' && v !== '0' && v !== 'false' && v !== 'off'
}

const READ_ONLY_SUBAGENTS: ReadonlySet<string> = new Set(['Explore', 'Plan'])
const WRITE_OPS_TOOLS: ReadonlySet<string> = new Set([VERIFY_TOOL_NAME, FLEET_TOOL_NAME, LANE_TOOL_NAME])

// The rtk form of a Bash call from `.hookd --compact-command`; empty, so unchanged, unless CLAUDE_CODE_RTK_REWRITE is on.
export const compactBash = (host: Host): ToolRewrite => {
  let cachedSessionId: Promise<string> | undefined
  return async call => {
    if (call.name !== 'Bash' || !isObject(call.input) || typeof call.input['command'] !== 'string') return undefined
    if (call.input['command'].trim() === '') return undefined
    const bin = await hookdBinary(host)
    if (bin === '') return undefined
    cachedSessionId ??= host.session.id()
    const stdin = JSON.stringify({
      hook_event_name: 'PreToolUse',
      tool_name: 'Bash',
      tool_input: call.input,
      session_id: await cachedSessionId,
    })
    const ran = await host.process.run([bin, '--compact-command'], { stdin, timeoutMs: DEFAULT_TIMEOUT_MS })
    const line = ran.stdout.trim()
    return line === '' || line === call.input['command'] ? undefined : { command: line }
  }
}

const codemode: Mod = async host => {
  const [rawCodeMode, rawCompact] = await Promise.all([host.env.get('CODEMODE'), host.env.get('CLAUDE_CODE_RTK_REWRITE')])
  const owned: Disposable[] = [
    host.commands.register(
      {
        name: 'codemode',
        description: 'Switch exact shell output on or off for this session; rtk follows',
        argumentHint: '[on|off|status]',
      },
      async args => ({ text: await runCodemode(host, args) }),
    ),
    host.tools.register(
      {
        name: GOROUTINES_TOOL_NAME,
        description: GOROUTINES_DESCRIPTION,
        inputSchema: GOROUTINES_TOOL_SCHEMA,
      },
      async input => {
        const req = goroutinesRequestOf(input)
        if (!req.ok) return { text: req.error }
        try {
          const res = await executeGoroutines(host, req.value.body, req.value.timeoutMs)
          return { text: res.ok ? res.value : `${GOROUTINES_TOOL_NAME}: ${res.error}` }
        } catch (err) {
          return { text: `${GOROUTINES_TOOL_NAME}: ${errorText(err)}` }
        }
      },
    ),
  ]
  owned.push(
    host.tools.register(
      {
        name: SLICE_TOOL_NAME,
        description:
          'Extract complete enclosing Go/Python/TypeScript/Markdown declaration bodies plus direct caller spans in one call.',
        inputSchema: SLICE_TOOL_SCHEMA,
      },
      async input => {
        const argv = sliceArgsOf(input)
        if (!argv.ok) return { text: argv.error }
        try {
          const doc = await runDocument(host, argv.value, RESULT_SCHEMAS)
          return { text: doc.ok ? formatSliceDoc(doc.value) : `${SLICE_TOOL_NAME}: ${doc.error}` }
        } catch (err) {
          return { text: `${SLICE_TOOL_NAME}: ${errorText(err)}` }
        }
      },
    ),
    host.tools.register(
      {
        name: CTX_SEARCH_TOOL_NAME,
        description:
          'Search local SQLite external-content FTS5 (Porter BM25 + Trigram RRF) across spilled outputs, logs, files, directories, and URLs.',
        inputSchema: CTX_SEARCH_TOOL_SCHEMA,
        isDeferred: true,
      },
      async input => {
        const argv = ctxSearchArgsOf(input)
        if (!argv.ok) return { text: argv.error }
        try {
          const doc = await runDocument(host, argv.value, RESULT_SCHEMAS)
          return { text: doc.ok ? formatCtxSearchDoc(doc.value) : `${CTX_SEARCH_TOOL_NAME}: ${doc.error}` }
        } catch (err) {
          return { text: `${CTX_SEARCH_TOOL_NAME}: ${errorText(err)}` }
        }
      },
    ),
    host.tools.register(
      {
        name: CTX_BATCH_TOOL_NAME,
        description:
          'Run multiple shell commands concurrently, index combined output into ctx_search, and return RRF-filtered snippets or a compact preview.',
        inputSchema: CTX_BATCH_TOOL_SCHEMA,
        isDeferred: true,
      },
      async input => {
        const argv = ctxBatchArgsOf(input)
        if (!argv.ok) return { text: argv.error }
        try {
          const doc = await runDocument(host, argv.value, RESULT_SCHEMAS)
          return { text: doc.ok ? formatCtxBatchDoc(doc.value) : `${CTX_BATCH_TOOL_NAME}: ${doc.error}` }
        } catch (err) {
          return { text: `${CTX_BATCH_TOOL_NAME}: ${errorText(err)}` }
        }
      },
    ),
    host.tools.register(
      {
        name: VERIFY_TOOL_NAME,
        description: 'Run touched-scope gofmt, build, vet, graph check, caps, markdown, mods, and optional tests concurrently.',
        inputSchema: VERIFY_TOOL_SCHEMA,
        isDeferred: true,
      },
      async input => {
        const argv = verifyArgsOf(input)
        if (!argv.ok) return { text: argv.error }
        try {
          const doc = await runDocument(host, argv.value, RESULT_SCHEMAS, { allowNonZeroExit: true, timeoutMs: 180_000 })
          return { text: doc.ok ? renderVerify(doc.value) : `${VERIFY_TOOL_NAME}: ${doc.error}` }
        } catch (err) {
          return { text: `${VERIFY_TOOL_NAME}: ${errorText(err)}` }
        }
      },
    ),
    host.tools.register(
      {
        name: FLEET_TOOL_NAME,
        description: 'Inspect tailnet harness hosts (default read-only) or pass sync=true to fast-forward, install, and check.',
        inputSchema: FLEET_TOOL_SCHEMA,
        isDeferred: true,
      },
      async input => {
        const argv = fleetArgsOf(input)
        if (!argv.ok) return { text: argv.error }
        try {
          const doc = await runDocument(host, argv.value, RESULT_SCHEMAS, { allowNonZeroExit: true, timeoutMs: 180_000 })
          return { text: doc.ok ? renderFleet(doc.value) : `${FLEET_TOOL_NAME}: ${doc.error}` }
        } catch (err) {
          return { text: `${FLEET_TOOL_NAME}: ${errorText(err)}` }
        }
      },
    ),
    host.tools.register(
      {
        name: LANE_TOOL_NAME,
        description: 'Deterministic worktree lane lifecycle: status, create (with warm Pi pre-start), gate, land, or sweep.',
        inputSchema: LANE_TOOL_SCHEMA,
        isDeferred: true,
      },
      async input => {
        const argv = laneArgsOf(input)
        if (!argv.ok) return { text: argv.error }
        try {
          const doc = await runDocument(host, argv.value, RESULT_SCHEMAS, { allowNonZeroExit: true, timeoutMs: 180_000 })
          const action = isObject(input) ? str(input['action']) : ''
          return { text: doc.ok ? renderLane(action, doc.value) : `${LANE_TOOL_NAME}: ${doc.error}` }
        } catch (err) {
          return { text: `${LANE_TOOL_NAME}: ${errorText(err)}` }
        }
      },
    ),
  )
  if (isCompactEnabled(rawCompact)) owned.push(host.tools.rewrite(compactBash(host)))
  const offer = host.tools.offer?.(req =>
    req.subagentType !== undefined && READ_ONLY_SUBAGENTS.has(req.subagentType) && WRITE_OPS_TOOLS.has(req.tool) ? false : undefined,
  )
  if (offer !== undefined) owned.push(offer)
  const tool = host.tools.register(
    {
      name: TOOL_NAME,
      description:
        'Run a bash, sh, python, javascript, or go script through the harness with raw output (no rtk rewrite). ' +
        'Batch several tool calls in one script and print only what you need.',
      inputSchema: TOOL_SCHEMA,
      isDeferred: !isCodeModeOn(rawCodeMode),
    },
    async input => {
      const request = requestOf(input, await host.session.id())
      if (!request.ok) return { text: request.error }
      try {
        const result = await execute(host, request.value)
        return { text: result.ok ? formatResult(result.value) : `${TOOL_NAME}: ${result.error}` }
      } catch (err) {
        return { text: `${TOOL_NAME}: ${errorText(err)}` }
      }
    },
  )
  owned.push(tool)
  return disposeAll(owned)
}

export default codemode
