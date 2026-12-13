// dispatch-spawn: spawn background dispatches from `/dispatch`, show running dispatches owned by this session as
// interactive full-width rows below the prompt hint line (with an inline live-tail and Stop drawer on click/Enter),
// and append each subagent's active dispatches and native background Bash tasks under that subagent's `AgentRow`.
//
//   /dispatch [--agent <id>] [--tier <t>] [--ability <a>[=<via>]]... <task>   start one in the background
//   /dispatch list                                                            list ones this session started
//   /dispatch cancel <id>                                                     stop one

import {
  arr,
  checkSchema,
  cliBinary,
  DEFAULT_TIMEOUT_MS,
  disposeAll,
  errorText,
  isObject,
  num,
  parseDocument,
  runDocument,
  str,
  type AgentState,
  type CallWatcher,
  type DispatchBand,
  type DispatchDetail,
  type DispatchItem,
  type Host,
  type JsonObject,
  type MessageRow,
  type Mod,
  type Result,
  type StreamHandle,
} from '../shared/host'

const EVENT_SCHEMAS = [1] as const
const TREE_SCHEMAS = [1] as const
const RECORD_SCHEMAS = [2] as const
const BAND_KEY = 'dispatch-spawn'
const POLL_MS = 5_000
const AGE_TICK_MS = 1_000
const TAIL_LAST_EVENTS = 24
const MAX_DRAWER_LINES = 6
const MAX_ROWS = 8
const TASK_CLIP = 32
const VALUE_FLAGS: readonly string[] = [
  '--agent',
  '--agent-type',
  '--role',
  '--tier',
  '--ability',
  '--workdir',
  '--effort',
  '--model',
  '--provider',
  '--profile',
  '--pool',
  '--runner',
]
const TERMINAL: readonly string[] = ['ok', 'failed', 'canceled', 'lost']
const AGENT_ENDED: readonly string[] = ['completed', 'failed', 'killed']
const DISPATCH_ID = /\b\d{8}T\d{6}\.\d{3}-[a-z0-9]+\b/g
const DISPATCH_CALL = /\bagents\s+(?:dispatch|ask)\b/
const NAMING_CALL = /\bagents\s+(?:wait|result)\b/
// A record may land slightly before the call hook fires, or late on a slow launch.
const CLAIM_EARLY_MS = 2_000
const CLAIM_LATE_MS = 120_000
const CLAIM_TTL_MS = 30 * 60_000
const MAX_SERVED_CACHE = 256
const MAX_COMPLETED_TRACKED = 32

export type SpawnRequest = { readonly flags: readonly string[]; readonly task: string }

export type Tracked = {
  readonly key: string
  readonly task: string
  readonly handle: StreamHandle
  readonly startedAt: number
  id: string
  status: string
  agent: string
  provider: string
  model: string
  tokensOut: number
  lastText: string
  readonly tail: TailBuffer
}

export type DispatchEvent = {
  readonly type: string
  readonly kind: string
  readonly id: string
  readonly status: string
  readonly agent: string
  readonly provider: string
  readonly model: string
  readonly tokensOut: number
  readonly toolName: string
  readonly text: string
  readonly error: string
}

export type TreeRow = {
  readonly progressAt?: number
  readonly activeTools?: number
  readonly evidenceNote?: string
  readonly id: string
  readonly status: string
  readonly agent: string
  readonly routeAgent?: string
  readonly provider: string
  readonly model: string
  readonly description: string
  readonly owner: string
  readonly startedAt: number
  readonly tokens: number
}

export type TailBuffer = {
  lines: string[]
  partialText: string
  tokens: number
}

export type BgTask = {
  readonly id: string
  readonly agentId: string
  readonly label: string
  readonly startedAt: number
}

// The newest dispatch one subagent ran: what a message row from that subagent shows after its sender's name.
export type LastLabel = {
  readonly dispatchId: string
  readonly sender: string
  readonly detail: string
  readonly startedAt: number
  readonly seenAt: number
}

export type Claim = {
  readonly agentId: string
  readonly at: number
  readonly agent: string
  readonly text: string
}

const squash = (text: string): string => text.replace(/\s+/g, ' ').trim()
const clip = (text: string, max: number): string => (text.length > max ? `${text.slice(0, max - 1)}…` : text)
export const idsIn = (text: string): readonly string[] => [...new Set(text.match(DISPATCH_ID) ?? [])]

export const formatAge = (ms: number): string => {
  if (ms <= 0) return ''
  const s = Math.floor(ms / 1000)
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  return m < 60 ? `${m}m${String(s % 60).padStart(2, '0')}s` : `${Math.floor(m / 60)}h${String(m % 60).padStart(2, '0')}m`
}

const withAge = (text: string, startedAt: number, now: number): string =>
  startedAt > 0 ? `${text} ${formatAge(now - startedAt)}` : text

// A record written before routes carried `served` shows Databricks' own spelling, as route.DisplayModel does.
const servedId = (route: JsonObject): string => {
  const served = str(route['served'])
  if (served !== '') return served
  const model = str(route['model'])
  const provider = str(route['provider'])
  if (
    model !== '' &&
    (provider === 'databricks' || provider === 'ai-gateway') &&
    !model.startsWith('databricks-') &&
    !model.startsWith('system.ai.') &&
    !model.startsWith('claude-fable-')
  ) {
    return `${provider === 'ai-gateway' || str(route['surface']) === 'gateway' ? 'system.ai.' : 'databricks-'}${model}`
  }
  return model
}

// The served model id and a clip of the task: a label's part after the roster agent.
export const detail = (model: string, what: string): string => {
  const task = clip(squash(what), TASK_CLIP)
  return `${model || '?'}${task !== '' ? `: ${task}` : ''}`
}

export const label = (agent: string, model: string, what: string): string => `${agent || '?'} ${detail(model, what)}`

const evidenceText = (r: TreeRow, now: number): string => {
  if (r.status !== 'running') return r.evidenceNote ? ` · ${r.evidenceNote}` : ''
  const tools = r.activeTools ? ` · active tools: ${r.activeTools}` : ''
  const progress = r.progressAt ? ` · progress ${Math.max(0, Math.floor((now - r.progressAt) / 1000))}s ago` : ''
  return tools + progress
}

export const rowText = (r: TreeRow, now: number): string =>
  withAge(label(r.agent, r.model, r.description || r.id), r.startedAt, now) + evidenceText(r, now)

export const bgTaskText = (task: BgTask, now: number): string =>
  withAge(`bg: ${clip(squash(task.label), TASK_CLIP) || task.id}`, task.startedAt, now)

export const describe = (t: Tracked): string => {
  const out = t.tokensOut > 0 ? ` ${t.tokensOut} out` : ''
  return `${label(t.agent, t.model, t.lastText || t.task)} [${t.id || t.key} ${t.status}${out}]`
}

export const readFailure = (reason: string): string => `dispatch: could not read the tree: ${clip(reason, 120)}`

const capRows = (lines: readonly string[]): readonly string[] =>
  lines.length > MAX_ROWS ? [...lines.slice(0, MAX_ROWS), `… ${lines.length - MAX_ROWS} more`] : lines

// Split `/dispatch` arguments into allowlisted value flags and task text so the task cannot smuggle CLI flags.
export const parseSpawn = (args: string): Result<SpawnRequest> => {
  const words = args.trim().split(/\s+/).filter(w => w !== '')
  const flags: string[] = []
  let i = 0
  while (i < words.length) {
    const word = words[i] ?? ''
    if (word === '--') {
      i++
      break
    }
    const eq = word.indexOf('=')
    const name = word.startsWith('--') && eq > 0 ? word.slice(0, eq) : word
    if (!VALUE_FLAGS.includes(name)) break
    if (name !== word) {
      flags.push(name, word.slice(eq + 1))
      i++
      continue
    }
    const value = words[i + 1]
    if (value === undefined) return { ok: false, error: `dispatch: ${word} needs a value` }
    flags.push(word, value)
    i += 2
  }
  const task = words.slice(i).join(' ')
  return task === '' ? { ok: false, error: 'dispatch: no task given' } : { ok: true, value: { flags, task } }
}

export const eventOf = (line: string): DispatchEvent | null => {
  if (line.trim() === '') return null
  const doc = parseDocument(line, EVENT_SCHEMAS)
  if (!doc.ok) return null
  const e = doc.value
  const d = isObject(e['dispatch']) ? e['dispatch'] : {}
  const route = isObject(d['route']) ? d['route'] : {}
  const usage = isObject(d['usage']) ? d['usage'] : isObject(e['usage']) ? e['usage'] : {}
  return {
    type: str(e['type']),
    kind: str(e['kind']),
    id: str(d['id']) || str(e['id']),
    status: str(d['status']) || str(e['status']),
    agent: str(d['agent_type']) || str(route['agent']),
    provider: str(route['provider']),
    model: servedId(route),
    tokensOut: num(usage['output_tokens']),
    toolName: str(e['tool_name']),
    text: str(e['text']),
    error: str(d['error']) || str(e['error']),
  }
}

export const newTailBuffer = (): TailBuffer => ({ lines: [], partialText: '', tokens: 0 })

const pushTailLine = (buf: TailBuffer, raw: string): void => {
  const clean = clip(squash(raw), 180)
  if (clean === '') return
  buf.lines.push(clean)
  if (buf.lines.length > MAX_DRAWER_LINES * 2) {
    buf.lines.splice(0, buf.lines.length - MAX_DRAWER_LINES * 2)
  }
}

const flushPartialTail = (buf: TailBuffer): void => {
  if (buf.partialText === '') return
  pushTailLine(buf, buf.partialText)
  buf.partialText = ''
}

export const ingestTailDoc = (buf: TailBuffer, doc: JsonObject): boolean => {
  const kind = str(doc['kind'])
  const text = str(doc['text'])
  if (kind === 'usage') {
    const u = isObject(doc['usage']) ? doc['usage'] : {}
    const total = num(u['input_tokens']) + num(u['output_tokens'])
    if (total > 0 && total !== buf.tokens) {
      buf.tokens = total
      return true
    }
    return false
  }
  if (kind === 'text') {
    if (text === '') return false
    const joined = buf.partialText + text
    const parts = joined.split('\n')
    buf.partialText = parts.pop() ?? ''
    for (const part of parts) pushTailLine(buf, part)
    return true
  }
  if (kind === 'thinking') {
    const clean = clip(squash(text), 160)
    if (clean === '') return false
    flushPartialTail(buf)
    const entry = `[thinking] ${clean}`
    const lastIdx = buf.lines.length - 1
    if (lastIdx >= 0 && (buf.lines[lastIdx] ?? '').startsWith('[thinking] ')) buf.lines[lastIdx] = entry
    else pushTailLine(buf, entry)
    return true
  }
  if (kind === 'tool_use') {
    flushPartialTail(buf)
    const detailText = squash(`${str(doc['tool_name'])} ${text}`)
    pushTailLine(buf, detailText !== '' ? `[tool] ${detailText}` : '[tool]')
    return true
  }
  if (kind === 'error') {
    flushPartialTail(buf)
    if (text !== '') pushTailLine(buf, `[error] ${text}`)
    return true
  }
  if (kind === 'done') {
    flushPartialTail(buf)
    const res = isObject(doc['result']) ? doc['result'] : {}
    const doneStatus = str(res['status']) || text || 'done'
    pushTailLine(buf, `[done] ${doneStatus}`)
    return true
  }
  return false
}

export const visibleTailLines = (buf: TailBuffer): readonly string[] => {
  const tail = squash(buf.partialText)
  const all = tail !== '' ? [...buf.lines, clip(tail, 180)] : buf.lines
  return all.slice(-MAX_DRAWER_LINES)
}

const applyEvent = (t: Tracked, e: DispatchEvent, rawDoc: JsonObject | null): void => {
  if (e.id) t.id = e.id
  if (e.status) t.status = e.status
  if (e.agent) t.agent = e.agent
  if (e.provider) t.provider = e.provider
  if (e.model) t.model = e.model
  if (e.tokensOut > 0) t.tokensOut = e.tokensOut
  if (e.text) t.lastText = e.text.split('\n').filter(l => l.trim() !== '').pop() ?? t.lastText
  if (e.error) t.lastText = e.error
  if (rawDoc !== null) ingestTailDoc(t.tail, rawDoc)
}

const walkTree = (node: unknown, out: TreeRow[]): void => {
  if (!isObject(node)) return
  const d = node['dispatch']
  if (isObject(d)) {
    const route = isObject(d['route']) ? d['route'] : {}
    const usage = isObject(d['usage']) ? d['usage'] : {}
    const ms = Date.parse(str(d['time']))
    const evidence = isObject(d['evidence']) && d['evidence']['schema'] === 1 ? d['evidence'] : null
    const note =
      evidence?.['read_only_violation'] === true
        ? 'read-only violation'
        : evidence?.['terminal'] === 'missing'
          ? 'missing result'
          : evidence?.['silent_no_op'] === true
            ? 'silent no-op'
            : evidence?.['no_edit'] === true
              ? 'no edits observed'
              : ''
    out.push({
      ...(evidence ? {
        progressAt: Date.parse(str(evidence['last_progress'])) || 0,
        activeTools: num(evidence['active_tools']),
        evidenceNote: note,
      } : {}),
      id: str(d['id']),
      status: str(d['status']),
      agent: str(d['agent_type']) || str(route['agent']),
      routeAgent: str(route['agent']),
      provider: str(route['provider']),
      model: servedId(route) || str(d['reported_model']),
      description: str(d['description']),
      owner: str(d['owner']),
      startedAt: Number.isNaN(ms) ? 0 : ms,
      tokens: num(usage['input_tokens']) + num(usage['output_tokens']),
    })
  }
  for (const child of arr(node['children'])) walkTree(child, out)
}

export const rowsOf = (doc: JsonObject): readonly TreeRow[] => {
  const rows: TreeRow[] = []
  for (const group of arr(doc['groups'])) {
    if (isObject(group)) for (const root of arr(group['roots'])) walkTree(root, rows)
  }
  return rows
}

export const readRows = async (host: Host, session: string): Promise<Result<readonly TreeRow[]>> => {
  const owner = session !== '' ? ['--owner', session] : []
  const doc = await runDocument(
    host,
    ['agents', 'dashboard', '--tree', '--status', 'running', ...owner, '--format', 'json'],
    TREE_SCHEMAS,
  )
  return doc.ok ? { ok: true, value: rowsOf(doc.value) } : doc
}

export const bandLines = (
  rows: readonly TreeRow[],
  session: string,
  mine: ReadonlySet<string>,
  now: number,
  fresh: readonly string[] = [],
  shown: ReadonlySet<string> = new Set(),
): readonly string[] => {
  const live = rows
    .filter(r => r.status === 'running' && !shown.has(r.id) && (mine.has(r.id) || (session !== '' && r.owner === session)))
    .sort((a, b) => b.startedAt - a.startedAt)
  return capRows([...fresh, ...live.map(r => `● ${rowText(r, now)}`)])
}

// ---------------------------------------------------------------------------------------------------------
// Subagent row attachment (dispatches + native background Bash tasks)

const claimDistance = (claim: Claim, row: TreeRow): number | null => {
  if (claim.agent !== '') {
    const want = claim.agent.toLowerCase()
    const rowAgent = row.agent.toLowerCase()
    const routeAgent = (row.routeAgent ?? '').toLowerCase()
    if ((rowAgent !== '' || routeAgent !== '') && want !== rowAgent && want !== routeAgent) return null
  }
  if (row.startedAt === 0 || row.startedAt < claim.at - CLAIM_EARLY_MS || row.startedAt > claim.at + CLAIM_LATE_MS) {
    return null
  }
  const desc = squash(row.description).replace(/…$/, '')
  const matched = desc === '' || claim.text.includes(desc)
  return Math.abs(row.startedAt - claim.at) + (matched ? 0 : CLAIM_EARLY_MS + CLAIM_LATE_MS)
}

export const linkClaims = (
  rows: readonly TreeRow[],
  claims: readonly Claim[],
  bound: ReadonlyMap<string, string>,
): { readonly bound: Map<string, string>; readonly remaining: Claim[] } => {
  const running = rows.filter(r => r.status === 'running')
  const runningIds = new Set(running.map(r => r.id))
  const next = new Map<string, string>()
  for (const [id, agentId] of bound) if (runningIds.has(id)) next.set(id, agentId)
  const pairs: { readonly claim: Claim; readonly id: string; readonly d: number }[] = []
  for (const claim of claims) {
    for (const row of running) {
      if (next.has(row.id)) continue
      const d = claimDistance(claim, row)
      if (d !== null) pairs.push({ claim, id: row.id, d })
    }
  }
  const taken = new Set<Claim>()
  for (const p of pairs.sort((a, b) => a.d - b.d)) {
    if (taken.has(p.claim) || next.has(p.id)) continue
    taken.add(p.claim)
    next.set(p.id, p.claim.agentId)
  }
  return { bound: next, remaining: claims.filter(c => !taken.has(c)) }
}

// Additional rows appended under each live subagent's native `AgentRow`, newest first.
export const agentChildRows = (
  rows: readonly TreeRow[],
  bound: ReadonlyMap<string, string>,
  bgTasks: ReadonlyMap<string, BgTask>,
  live: ReadonlySet<string>,
  now: number,
): Readonly<Record<string, readonly string[]>> => {
  const by = new Map<string, { readonly startedAt: number; readonly text: string }[]>()
  const push = (agentId: string, startedAt: number, text: string): void => {
    if (!live.has(agentId)) return
    let list = by.get(agentId)
    if (!list) {
      list = []
      by.set(agentId, list)
    }
    list.push({ startedAt, text })
  }
  for (const r of rows) {
    const agentId = bound.get(r.id)
    if (r.status === 'running' && agentId !== undefined) push(agentId, r.startedAt, rowText(r, now))
  }
  for (const task of bgTasks.values()) push(task.agentId, task.startedAt, bgTaskText(task, now))
  const out: Record<string, readonly string[]> = {}
  for (const [agentId, entries] of by) {
    entries.sort((a, b) => b.startedAt - a.startedAt)
    out[agentId] = capRows(entries.map(e => e.text))
  }
  return out
}

// Each subagent's newest linked dispatch label, kept once that dispatch ends; `agents` is null when the list failed.
export const lastLabels = (
  rows: readonly TreeRow[],
  bound: ReadonlyMap<string, string>,
  prev: ReadonlyMap<string, LastLabel>,
  agents: readonly AgentState[] | null,
  now: number,
): Map<string, LastLabel> => {
  const senders = new Map((agents ?? []).map(a => [a.id, a.name || a.type]))
  const next = new Map<string, LastLabel>()
  // An entry goes only when the engine dropped its agent and the dispatch was last seen running a TTL ago.
  for (const [agentId, kept] of prev) {
    if (agents !== null && !senders.has(agentId) && kept.seenAt <= now - CLAIM_TTL_MS) continue
    next.set(agentId, { ...kept, sender: senders.get(agentId) ?? kept.sender })
  }
  for (const r of rows) {
    const agentId = bound.get(r.id)
    if (r.status !== 'running' || agentId === undefined) continue
    const kept = next.get(agentId)
    if (kept !== undefined && r.startedAt < kept.startedAt) continue
    next.set(agentId, labelOfRow(r, senders.get(agentId) ?? kept?.sender ?? r.agent, now))
  }
  return next
}

const labelOfRow = (r: TreeRow, sender: string, now: number): LastLabel => ({
  dispatchId: r.id,
  sender,
  detail: detail(r.model, r.description || r.id) + (r.evidenceNote ? ` · ${r.evidenceNote}` : ''),
  startedAt: r.startedAt,
  seenAt: now,
})

// A record read by id becomes its subagent's label unless that subagent already holds a newer dispatch.
export const withRecord = (
  labels: ReadonlyMap<string, LastLabel>,
  agentId: string,
  r: TreeRow,
  now: number,
): Map<string, LastLabel> => {
  const next = new Map(labels)
  const kept = next.get(agentId)
  if (kept === undefined || r.startedAt >= kept.startedAt) next.set(agentId, labelOfRow(r, kept?.sender ?? r.agent, now))
  return next
}

// One dispatch record by id, for a dispatch no 5 s read saw running; the verb exits 1 for a failed one and still prints.
export const readRecord = async (host: Host, id: string): Promise<TreeRow | null> => {
  try {
    const argv = [await cliBinary(host), 'agents', 'result', '--format', 'json', id]
    const ran = await host.process.run(argv, { timeoutMs: DEFAULT_TIMEOUT_MS })
    const doc: unknown = JSON.parse(ran.stdout)
    if (!isObject(doc) || !checkSchema(doc['dispatch'], RECORD_SCHEMAS).ok) return null
    const rows: TreeRow[] = []
    walkTree(doc, rows)
    return rows[0] ?? null
  } catch {
    return null
  }
}

const hookdBinaryCache = new WeakMap<Host, Promise<string>>()

// `.hookd` sits in `<config dir>/bin`, beside `<config dir>/mods`, the first entry every launch puts in CLAUDE_CODE_PLUGIN_DIRS.
const hookdBinary = (host: Host): Promise<string> => {
  const cached = hookdBinaryCache.get(host)
  if (cached !== undefined) return cached
  const pending = host.env.get('CLAUDE_CODE_PLUGIN_DIRS').then(raw => {
    const dirs = raw?.split(/[:,]/)[0]?.trim() ?? ''
    return dirs === '' ? '' : `${dirs.replace(/\/+$/, '').replace(/\/[^/]*$/, '')}/bin/.hookd`
  })
  hookdBinaryCache.set(host, pending)
  return pending
}

// The served model id an Agent call's description lacks, from the rewrite hook's own resolver ('' when it has one).
export const readServedModel = async (host: Host, input: unknown): Promise<string> => {
  try {
    const bin = await hookdBinary(host)
    if (bin === '') return ''
    const stdin = JSON.stringify({ hook_event_name: 'PreToolUse', tool_name: 'Agent', tool_input: input })
    const ran = await host.process.run([bin, '--served-model'], { stdin, timeoutMs: DEFAULT_TIMEOUT_MS })
    return ran.stdout.trim()
  } catch {
    return ''
  }
}

// Auto mode keeps an Agent description as written, so the served id is shown under the agent it names instead.
export const modelRows = (
  served: ReadonlyMap<string, string>,
  agents: readonly AgentState[],
): Readonly<Record<string, readonly string[]>> => {
  const out: Record<string, readonly string[]> = {}
  for (const a of agents) {
    const model = served.get(agentKey(a.type, a.description))
    if (model !== undefined && model !== '' && !AGENT_ENDED.includes(a.status)) out[a.id] = [model]
  }
  return out
}

const agentKey = (type: string, description: string): string => `${type.toLowerCase()}\u0000${squash(description)}`

// What a message row shows after its sender: the sender's dispatch its body names, else its only kept dispatch.
// Two kept dispatches under one sender name cannot be told apart from the row, so that row stays the engine's.
export const messageDetail = (labels: ReadonlyMap<string, LastLabel>, row: MessageRow): string | undefined => {
  const named = new Set(idsIn(row.text))
  const bySender = [...labels.values()].filter(l => l.sender === row.sender)
  const byId = bySender.find(l => named.has(l.dispatchId))
  if (byId !== undefined) return byId.detail
  return bySender.length === 1 ? bySender[0]?.detail : undefined
}

const subagentTracker = (host: Host, redraw: () => void) => {
  let claims: Claim[] = []
  let bound = new Map<string, string>()
  let labels = new Map<string, LastLabel>()
  const bgTasks = new Map<string, BgTask>()
  let live = new Set<string>()
  let agentList: readonly AgentState[] = []
  const served = new Map<string, string>()
  const setServed = (key: string, model: string): void => {
    served.delete(key)
    served.set(key, model)
    if (served.size > MAX_SERVED_CACHE) {
      const oldest = served.keys().next().value
      if (oldest !== undefined) served.delete(oldest)
    }
  }
  const dropBg = (taskId: string): void => {
    if (taskId !== '' && bgTasks.delete(taskId)) redraw()
  }
  // The ids a dispatch call printed are exact, so its label needs no read that happened to see it running.
  const learn = async (id: string, agentId: string): Promise<void> => {
    for (const l of labels.values()) if (l.dispatchId === id) return
    const record = await readRecord(host, id)
    if (record !== null) labels = withRecord(labels, agentId, record, Date.now())
  }
  const watcher: CallWatcher = call => {
    if (call.name === 'TaskStop' && isObject(call.input)) {
      const taskId = str(call.input['task_id']) || str(call.input['shell_id'])
      return taskId !== '' ? () => dropBg(taskId) : undefined
    }
    if (call.name === 'Agent' && isObject(call.input)) {
      const rawType = str(call.input['subagent_type'])
      const desc = str(call.input['description'])
      const key = agentKey(rawType || 'claude', desc)
      const generic = rawType === '' || rawType.toLowerCase() === 'general-purpose'
      void readServedModel(host, call.input).then(model => {
        if (model === '') return
        setServed(key, model)
        if (generic) {
          setServed(agentKey('claude', desc), model)
          setServed(agentKey('general-purpose', desc), model)
        }
      })
      return
    }
    if (call.name !== 'Bash' || call.agentId === undefined) return
    const agentId = call.agentId
    const command = isObject(call.input) ? str(call.input['command']) : ''
    const description = isObject(call.input) ? str(call.input['description']) : ''
    if (NAMING_CALL.test(command)) for (const id of idsIn(command)) if (!bound.has(id)) bound.set(id, agentId)
    const isDispatch = DISPATCH_CALL.test(command)
    const claimedAgent =
      /--agent-type[=\s]+([A-Za-z0-9_-]+)/.exec(command)?.[1] ??
      /--agent[=\s]+([A-Za-z0-9_-]+)/.exec(command)?.[1] ??
      ''
    const claim: Claim | undefined = isDispatch ? { agentId, at: Date.now(), agent: claimedAgent, text: squash(command) } : undefined
    if (claim) claims.push(claim)
    const detached = isDispatch && /--background\b/.test(command)
    return out => {
      if (detached) for (const id of idsIn(out.text)) if (!bound.has(id)) bound.set(id, agentId)
      if (isDispatch) for (const id of idsIn(out.text)) void learn(id, agentId)
      if (claim && !out.background) claims = claims.filter(c => c !== claim)
      if (!isDispatch && out.backgroundTaskId !== undefined && out.backgroundTaskId !== '') {
        bgTasks.set(out.backgroundTaskId, { id: out.backgroundTaskId, agentId, label: description || command, startedAt: Date.now() })
      }
      redraw()
    }
  }
  const refresh = async (rows: readonly TreeRow[], readOK: boolean): Promise<void> => {
    const cutoff = Date.now() - CLAIM_TTL_MS
    if (readOK) {
      const linked = linkClaims(rows, claims, bound)
      bound = linked.bound
      claims = linked.remaining
    }
    claims = claims.filter(c => c.at > cutoff)
    let agents: readonly AgentState[] | null = null
    try {
      agents = await host.agents.list()
    } catch {
      // with no agent list, linked dispatches fall back to the band
    }
    agentList = agents ?? []
    live = new Set(agentList.filter(a => !AGENT_ENDED.includes(a.status)).map(a => a.id))
    labels = lastLabels(rows, bound, labels, agents, Date.now())
    for (const [id, task] of bgTasks) {
      if (!live.has(task.agentId) || task.startedAt <= cutoff) bgTasks.delete(id)
    }
  }
  return {
    watcher,
    onTaskDone: dropBg,
    refresh,
    shown: (): ReadonlySet<string> => {
      const ids = new Set<string>()
      for (const [id, agentId] of bound) if (live.has(agentId)) ids.add(id)
      return ids
    },
    rows: (rows: readonly TreeRow[], now: number) => {
      const child = agentChildRows(rows, bound, bgTasks, live, now)
      const models = modelRows(served, agentList)
      const out: Record<string, readonly string[]> = { ...child }
      for (const [id, model] of Object.entries(models)) out[id] = [...model, ...(child[id] ?? [])]
      return out
    },
    messageDetail: (row: MessageRow): string | undefined => messageDetail(labels, row),
  }
}

const dispatchSpawn: Mod = host => {
  const tracked = new Map<string, Tracked>()
  const stopping = new Set<string>()
  let counter = 0
  let rows: readonly TreeRow[] = []
  let failure = ''
  let session = ''
  let polling = false
  let disposed = false
  let expandedId: string | null = null
  let tailTarget = ''
  let tailHandle: StreamHandle | null = null
  let tailBuffer: TailBuffer = newTailBuffer()
  let tailRedrawQueued = false

  const scheduleTailRedraw = (): void => {
    if (tailRedrawQueued || disposed) return
    tailRedrawQueued = true
    void Promise.resolve().then(() => {
      tailRedrawQueued = false
      if (!disposed) redraw()
    })
  }

  const stopTail = (): void => {
    const active = tailHandle
    tailHandle = null
    tailTarget = ''
    tailBuffer = newTailBuffer()
    active?.cancel()
  }

  const startTail = async (dispatchId: string): Promise<void> => {
    if (disposed || dispatchId === '' || dispatchId.startsWith('local-') || tailTarget === dispatchId) return
    stopTail()
    tailTarget = dispatchId
    const buf = newTailBuffer()
    tailBuffer = buf
    const bin = await cliBinary(host)
    if (disposed || tailTarget !== dispatchId) return
    const handle = host.process.stream([
      bin,
      'agents',
      'tail',
      '--follow',
      '--last',
      String(TAIL_LAST_EVENTS),
      '--format',
      'json',
      dispatchId,
    ])
    tailHandle = handle
    void (async () => {
      try {
        for await (const line of handle.lines) {
          if (disposed || tailHandle !== handle) break
          const parsed = parseDocument(line, EVENT_SCHEMAS)
          if (!parsed.ok || !ingestTailDoc(buf, parsed.value)) continue
          scheduleTailRedraw()
        }
      } catch {
        // An ended or missing event file leaves whatever lines already arrived.
      } finally {
        if (tailHandle === handle && !disposed) redraw()
      }
    })()
  }

  const findTracked = (id: string): Tracked | undefined => {
    const direct = tracked.get(id)
    if (direct !== undefined) return direct
    for (const t of tracked.values()) if (t.id === id) return t
    return undefined
  }

  const hasRunningLocal = (): boolean => {
    for (const t of tracked.values()) if (!TERMINAL.includes(t.status)) return true
    return false
  }

  const pruneTracked = (): void => {
    let completed = 0
    for (const t of tracked.values()) if (TERMINAL.includes(t.status)) completed++
    if (completed <= MAX_COMPLETED_TRACKED) return
    for (const [key, t] of tracked) {
      if (completed <= MAX_COMPLETED_TRACKED) break
      if (TERMINAL.includes(t.status)) {
        tracked.delete(key)
        completed--
      }
    }
  }

  const setExpanded = (nextId: string | null): void => {
    if (disposed) return
    expandedId = nextId
    if (nextId === null) {
      stopTail()
      redraw()
      return
    }
    const local = findTracked(nextId)
    const realId = local !== undefined ? local.id : nextId
    if (realId !== '' && !realId.startsWith('local-')) void startTail(realId)
    else stopTail()
    redraw()
  }

  const stopDispatch = async (targetId: string): Promise<string> => {
    const local = findTracked(targetId)
    const realId = local !== undefined && local.id !== '' ? local.id : targetId
    stopping.add(targetId)
    if (realId !== '') stopping.add(realId)
    redraw()
    if (local !== undefined && !TERMINAL.includes(local.status)) {
      local.handle.cancel()
    }
    if (realId !== '' && !realId.startsWith('local-')) {
      try {
        const bin = await cliBinary(host)
        const ran = await host.process.run([bin, 'agents', 'cancel', realId], { timeoutMs: DEFAULT_TIMEOUT_MS })
        void poll()
        if (ran.exitCode !== 0 && local === undefined) {
          stopping.delete(targetId)
          stopping.delete(realId)
          redraw()
          const why = ran.stderr.trim().split('\n')[0] || ran.stdout.trim().split('\n')[0] || `exit ${ran.exitCode}`
          return `dispatch: cancel ${realId} failed (${why})`
        }
      } catch (err) {
        if (local === undefined) {
          stopping.delete(targetId)
          stopping.delete(realId)
          redraw()
          return `dispatch: cancel ${realId} failed (${errorText(err)})`
        }
      }
    }
    return `dispatch: cancel sent to ${realId || targetId}`
  }

  const buildItems = (now: number, shown: ReadonlySet<string>): readonly DispatchItem[] => {
    const mine = new Set([...tracked.values()].map(t => t.id).filter(id => id !== ''))
    const listed = new Set(rows.map(r => r.id))
    const spawned: DispatchItem[] = [...tracked.values()]
      .filter(t => !TERMINAL.includes(t.status) && (t.id === '' || !listed.has(t.id)))
      .map(t => {
        const rowId = t.id || t.key
        const isStopping = stopping.has(rowId) || stopping.has(t.key)
        const tok = t.tail.tokens > 0 ? t.tail.tokens : t.tokensOut
        return {
          id: rowId,
          agent: t.agent,
          model: t.model,
          provider: t.provider,
          task: squash(t.lastText || t.task),
          status: t.status,
          age: formatAge(now - t.startedAt),
          ...(tok > 0 ? { tokens: tok } : {}),
          ...(isStopping ? { stopping: true } : {}),
        }
      })
    if (failure !== '') return spawned
    const live: DispatchItem[] = rows
      .filter(r => r.status === 'running' && !shown.has(r.id) && (mine.has(r.id) || (session !== '' && r.owner === session)))
      .sort((a, b) => b.startedAt - a.startedAt)
      .map(r => {
        const isStopping = stopping.has(r.id)
        const tok = tailTarget === r.id && tailBuffer.tokens > 0 ? tailBuffer.tokens : r.tokens
        return {
          id: r.id,
          agent: r.agent,
          model: r.model,
          provider: r.provider,
          task: squash(r.description) + evidenceText(r, now),
          status: r.status,
          age: r.startedAt > 0 ? formatAge(now - r.startedAt) : '',
          ...(tok > 0 ? { tokens: tok } : {}),
          ...(isStopping ? { stopping: true } : {}),
        }
      })
    return [...spawned, ...live]
  }

  const buildExpanded = (items: readonly DispatchItem[]): DispatchDetail | undefined => {
    if (expandedId === null) return undefined
    const active = items.find(i => i.id === expandedId)
    if (active === undefined) return undefined
    const local = findTracked(active.id)
    if (local !== undefined && expandedId === local.key && local.id !== '') {
      expandedId = local.id
    }
    if (local !== undefined && local.id !== '' && tailTarget !== local.id) {
      void startTail(local.id)
    }
    const streamLines = tailTarget === active.id ? visibleTailLines(tailBuffer) : []
    const localLines = local !== undefined ? visibleTailLines(local.tail) : []
    const lines = streamLines.length > 0 ? streamLines : localLines
    const stateText = `${active.stopping ? 'stopping' : active.status || 'running'}${active.age !== '' ? ` ${active.age}` : ''}`
    const header = [
      active.agent || '?',
      active.model || '?',
      ...(active.provider !== '' ? [active.provider] : []),
      stateText,
    ].join(' · ')
    return {
      id: active.id,
      header,
      task: active.task,
      lines,
      canStop: !TERMINAL.includes(active.status),
      ...(active.stopping ? { stopping: true } : {}),
    }
  }

  const redraw = (): void => {
    if (disposed) return
    const now = Date.now()
    const shown = tracker.shown()
    const items = buildItems(now, shown)
    if (expandedId !== null && !items.some(i => i.id === expandedId)) {
      const upgraded = [...tracked.values()].find(t => t.key === expandedId && t.id !== '' && items.some(i => i.id === t.id))
      if (upgraded !== undefined) expandedId = upgraded.id
      else {
        expandedId = null
        stopTail()
      }
    }
    const expanded = buildExpanded(items)
    const errText = failure !== '' ? readFailure(failure) : ''
    const band: DispatchBand | null =
      items.length === 0 && errText === ''
        ? null
        : {
            rows: items,
            ...(errText !== '' ? { error: errText } : {}),
            ...(expanded !== undefined ? { expanded } : {}),
            onToggle: id => setExpanded(id),
            onStop: id => {
              void stopDispatch(id).then(msg => {
                if (!disposed) host.ui.notify(msg)
              })
            },
          }
    host.ui.setDispatches(band)
    const attached = tracker.rows(failure !== '' ? [] : rows, now)
    host.ui.setAgentRows(BAND_KEY, Object.keys(attached).length > 0 ? attached : null)
  }

  const tracker = subagentTracker(host, redraw)
  const watching = host.tools.watch(tracker.watcher)
  const taskNotifications = host.session.onTaskNotification(id => tracker.onTaskDone(id))
  const messageLabels = host.ui.labelMessages(tracker.messageDetail)

  // Re-read the session id each poll because `/clear` continues under a new session id.
  const poll = async (): Promise<void> => {
    if (polling || disposed) return
    polling = true
    try {
      session = await host.session.id()
      const read = await readRows(host, session)
      rows = read.ok ? read.value : []
      failure = read.ok ? '' : read.error
      const liveIds = new Set(rows.map(r => r.id))
      for (const id of stopping) {
        if (!id.startsWith('local-') && !liveIds.has(id)) stopping.delete(id)
      }
      await tracker.refresh(rows, read.ok)
    } catch (err) {
      rows = []
      failure = errorText(err)
    } finally {
      polling = false
    }
    redraw()
  }
  const poller = host.timers.every(POLL_MS, () => void poll())
  const ageTicker = host.timers.every(AGE_TICK_MS, () => {
    if (disposed) return
    if (rows.length > 0 || hasRunningLocal()) redraw()
  })
  void poll()

  const follow = async (t: Tracked): Promise<void> => {
    try {
      for await (const line of t.handle.lines) {
        const doc = parseDocument(line, EVENT_SCHEMAS)
        const e = eventOf(line)
        if (!e) continue
        applyEvent(t, e, doc.ok ? doc.value : null)
        redraw()
      }
      const end = await t.handle.done
      if (!TERMINAL.includes(t.status)) {
        t.status = end.exitCode === 0 ? 'ok' : 'failed'
        if (end.exitCode !== 0 && end.stderr.trim()) t.lastText = end.stderr.trim().split('\n')[0] ?? t.lastText
      }
    } catch (err) {
      t.status = 'failed'
      t.lastText = errorText(err)
    }
    stopping.delete(t.key)
    if (t.id !== '') stopping.delete(t.id)
    pruneTracked()
    redraw()
    if (!disposed) host.ui.notify(`dispatch ${describe(t)}`)
  }

  const spawn = async (request: SpawnRequest): Promise<Tracked> => {
    const argv = [await cliBinary(host), 'agents', 'dispatch', ...request.flags, '--format', 'stream', '--', request.task]
    const owner = await host.session.id()
    counter++
    const t: Tracked = {
      key: `local-${counter}`,
      task: request.task,
      handle: host.process.stream(argv, { env: { CLAUDE_CODE_SESSION_ID: owner } }),
      startedAt: Date.now(),
      id: '',
      status: 'starting',
      agent: '',
      provider: '',
      model: '',
      tokensOut: 0,
      lastText: '',
      tail: newTailBuffer(),
    }
    tracked.set(t.key, t)
    redraw()
    void follow(t)
    return t
  }

  const command = host.commands.register(
    {
      name: 'dispatch',
      description: 'Start a background dispatch, list or cancel them',
      argumentHint: '[list | cancel <id> | [--agent <id>] [--ability <a>] <task>]',
    },
    async args => {
      const trimmed = args.trim()
      if (trimmed === 'list' || trimmed === '') {
        const all = [...tracked.values()]
        return { text: all.length > 0 ? all.map(describe).join('\n') : 'dispatch: none started in this session' }
      }
      const cancel = /^cancel\s+(\S+)$/.exec(trimmed)
      if (cancel?.[1] !== undefined) {
        return { text: await stopDispatch(cancel[1]) }
      }
      const request = parseSpawn(trimmed)
      if (!request.ok) return { text: request.error }
      try {
        const t = await spawn(request.value)
        return { text: `dispatch: started ${t.key}` }
      } catch (err) {
        return { text: `dispatch: could not start (${errorText(err)})` }
      }
    },
  )

  const cleanup = {
    dispose(): void {
      disposed = true
      stopTail()
      for (const t of tracked.values()) if (!TERMINAL.includes(t.status)) t.handle.cancel()
      host.ui.setDispatches(null)
      host.ui.setBand(BAND_KEY, null)
      host.ui.setAgentRows(BAND_KEY, null)
    },
  }

  return disposeAll([command, poller, ageTicker, watching, taskNotifications, messageLabels, cleanup])
}

export default dispatchSpawn
