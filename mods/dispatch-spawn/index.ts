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
  type AgentRowLabeller,
  type AgentRowLine,
  type AgentSpawnReceipt,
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
import {
  formatAge, formatAgentRowBody, formatNativeAgentLabel, idsIn, ingestTailDoc, newTailBuffer, parseRowMode, parseSpawn,
  readFailure, resolveTierModel, sweepAgentReceipts, bgLine, childLine, CLAIM_EARLY_MS, linkWindows, MAIN_LOOP,
  type CallWindow, THIN_WRAPPERS, visibleTailLines, writeAgentReceipt, writeModeReceipt,
  type SpawnRequest, type SubagentRowMode, type TailBuffer, type TierDefaults,
} from './rows'

export {
  formatAge, formatNativeAgentLabel, idsIn, ingestTailDoc, newTailBuffer, parseRowMode, parseSpawn, readFailure,
  visibleTailLines, type SpawnRequest, type SubagentRowMode, type TailBuffer,
} from './rows'

const EVENT_SCHEMAS = [1] as const
const TREE_SCHEMAS = [1] as const
const RECORD_SCHEMAS = [2] as const
const BAND_KEY = 'dispatch-spawn'
const POLL_MS = 5_000
const AGE_TICK_MS = 1_000
const TAIL_LAST_EVENTS = 24
const MAX_ROWS = 8
const TASK_CLIP = 32
const TERMINAL: readonly string[] = ['ok', 'failed', 'canceled', 'lost']
const AGENT_ENDED: readonly string[] = ['completed', 'failed', 'killed']
const DISPATCH_CALL = /\bagents\s+(?:dispatch|ask)\b/
const NAMING_CALL = /\bagents\s+(?:wait|result)\b/
// A record may land slightly before the call hook fires, or late on a slow launch.
const CLAIM_LATE_MS = 120_000
const CLAIM_TTL_MS = 30 * 60_000
const MAX_SERVED_CACHE = 256
const MAX_COMPLETED_TRACKED = 32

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
  readonly model?: string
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

export const describe = (t: Tracked): string => {
  const out = t.tokensOut > 0 ? ` ${t.tokensOut} out` : ''
  return `${label(t.agent, t.model, t.lastText || t.task)} [${t.id || t.key} ${t.status}${out}]`
}

const capRows = (lines: readonly string[]): readonly string[] =>
  lines.length > MAX_ROWS ? [...lines.slice(0, MAX_ROWS), `… ${lines.length - MAX_ROWS} more`] : lines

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
): Readonly<Record<string, readonly AgentRowLine[]>> => {
  const by = new Map<string, { readonly startedAt: number; readonly line: AgentRowLine }[]>()
  const push = (agentId: string, startedAt: number, line: AgentRowLine): void => {
    if (!live.has(agentId)) return
    let list = by.get(agentId)
    if (!list) {
      list = []
      by.set(agentId, list)
    }
    list.push({ startedAt, line })
  }
  for (const r of rows) {
    const agentId = bound.get(r.id)
    if (r.status === 'running' && agentId !== undefined) push(agentId, r.startedAt, childLine(r, now))
  }
  for (const task of bgTasks.values()) push(task.agentId, task.startedAt, bgLine(task, now))
  const out: Record<string, readonly AgentRowLine[]> = {}
  for (const [agentId, entries] of by) {
    entries.sort((a, b) => b.startedAt - a.startedAt)
    const lines = entries.map(e => e.line)
    out[agentId] = lines.length > MAX_ROWS ? [...lines.slice(0, MAX_ROWS), { text: `… ${lines.length - MAX_ROWS} more` }] : lines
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
  ...(r.model !== '' ? { model: r.model } : {}),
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

// Fetch by id when polling missed the dispatch; failed dispatches still print a record despite exit 1.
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

// `.hookd` sits beside `mods` in `<config dir>/bin`; launches put `mods` first in CLAUDE_CODE_PLUGIN_DIRS.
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

const subagentTracker = (host: Host, redraw: () => void, getSession: () => string) => {
  let claims: Claim[] = []
  let bound = new Map<string, string>()
  let labels = new Map<string, LastLabel>()
  const bgTasks = new Map<string, BgTask>()
  const windows = new Map<number, CallWindow>()
  let windowSeq = 0
  const closeWindow = (key: number, taskId: string | undefined): void => {
    const w = windows.get(key)
    if (w === undefined) return
    windows.set(key, taskId !== undefined && taskId !== '' ? { ...w, taskId } : { ...w, end: Date.now() })
  }
  let live = new Set<string>()
  let agentList: readonly AgentState[] = []
  let latestRows: readonly TreeRow[] = []
  let rowMode: SubagentRowMode = 'native'
  let tierDefaults: TierDefaults = { hostModel: '', haiku: '', sonnet: '', opus: '' }
  const served = new Map<string, string>()
  const spawnReceipts = new Map<string, AgentSpawnReceipt>()
  const spawnedToolUses = new Set<string>()
  const writtenReceipts = new Map<string, { readonly sig: string; readonly at: number }>()
  let lastModeTouch = 0
  const MODE_TOUCH_MS = 60 * 60 * 1000

  const setBounded = <K, V>(map: Map<K, V>, key: K, val: V): void => {
    map.delete(key)
    map.set(key, val)
    if (map.size > MAX_SERVED_CACHE) {
      const oldest = map.keys().next().value
      if (oldest !== undefined) map.delete(oldest)
    }
  }
  const noteToolUse = (id: string): void => {
    if (id === '') return
    spawnedToolUses.delete(id)
    spawnedToolUses.add(id)
    if (spawnedToolUses.size > MAX_SERVED_CACHE) {
      const oldest = spawnedToolUses.values().next().value
      if (oldest !== undefined) spawnedToolUses.delete(oldest)
    }
  }
  const syncModeReceipt = (mode: SubagentRowMode): void => {
    const sess = getSession()
    const write = (sid: string): void => {
      if (sid === '') return
      lastModeTouch = Date.now()
      writeModeReceipt(host, sid, mode)
    }
    if (sess !== '') write(sess)
    else void host.session.id().then(write).catch(() => undefined)
  }

  const syncReceipt = (agentId: string, agentType: string, model: string, description: string): void => {
    if (rowMode !== 'native' || model === '') return
    const sess = getSession()
    const write = (sid: string): void => {
      if (sid === '') return
      const now = Date.now()
      if (now - lastModeTouch >= MODE_TOUCH_MS) {
        lastModeTouch = now
        writeModeReceipt(host, sid, rowMode)
      }
      const sig = `${sid}\u0000${model}\u0000${description}`
      const prev = writtenReceipts.get(agentId)
      if (prev !== undefined && prev.sig === sig && now - prev.at < MODE_TOUCH_MS) return
      setBounded(writtenReceipts, agentId, { sig, at: now })
      writeAgentReceipt(host, sid, agentId, agentType, model, description)
    }
    if (sess !== '') write(sess)
    else void host.session.id().then(write).catch(() => undefined)
  }

  void Promise.all([
    host.env.get('CLAUDE_CODE_AGENT_ROW_MODE'),
    host.env.get('ANTHROPIC_MODEL'),
    host.env.get('ANTHROPIC_DEFAULT_HAIKU_MODEL'),
    host.env.get('ANTHROPIC_DEFAULT_SONNET_MODEL'),
    host.env.get('ANTHROPIC_DEFAULT_OPUS_MODEL'),
  ])
    .then(([envMode, hostModel, haiku, sonnet, opus]) => {
      const parsed = parseRowMode(envMode)
      if (parsed !== null) rowMode = parsed
      tierDefaults = {
        hostModel: hostModel ?? '',
        haiku: haiku ?? '',
        sonnet: sonnet ?? '',
        opus: opus ?? '',
      }
      syncModeReceipt(rowMode)
      void host.session.id().then(sid => sweepAgentReceipts(host, sid)).catch(() => undefined)
      host.ui.invalidateStatusLine()
      redraw()
    })
    .catch(() => undefined)

  const boundModelFor = (agentId: string): string => {
    for (const r of latestRows) {
      if (r.status === 'running' && bound.get(r.id) === agentId && r.model !== '') return r.model
    }
    return labels.get(agentId)?.model ?? ''
  }

  const resolvedModelFor = (agentId: string, type: string, description: string, liveModel?: string): string => {
    if (THIN_WRAPPERS.has(type.toLowerCase())) {
      return boundModelFor(agentId) || served.get(agentKey(type, description)) || ''
    }
    const direct = resolveTierModel(liveModel || spawnReceipts.get(agentId)?.model || '', tierDefaults)
    if (direct !== '') return direct
    return rowMode === 'legacy' ? (served.get(agentKey(type, description)) ?? '') : ''
  }

  const onSpawn = (receipt: AgentSpawnReceipt): void => {
    setBounded(spawnReceipts, receipt.agentId, receipt)
    noteToolUse(receipt.toolUseId)
    if (!THIN_WRAPPERS.has(receipt.subagentType.toLowerCase())) {
      const model = resolveTierModel(receipt.model, tierDefaults)
      syncReceipt(receipt.agentId, receipt.subagentType, model, receipt.description)
    } else {
      const target = served.get(agentKey(receipt.subagentType, receipt.description)) ?? ''
      if (target !== '') syncReceipt(receipt.agentId, receipt.subagentType, target, receipt.description)
    }
    host.ui.invalidateStatusLine()
    redraw()
  }

  const labelAgentRow: AgentRowLabeller = row => {
    if (rowMode !== 'native') return undefined
    const model = resolvedModelFor(row.id, row.type, row.description, row.model)
    if (model === '') return undefined
    const label = formatNativeAgentLabel(model, row.type, row.label, row.description)
    return { label, body: formatAgentRowBody(row.type, label, row.tokens, row.startedAt, Date.now(), row.width) }
  }

  const setRowMode = (next: SubagentRowMode): string => {
    rowMode = next
    syncModeReceipt(rowMode)
    if (rowMode === 'native') {
      writtenReceipts.clear()
      for (const a of agentList) {
        if (AGENT_ENDED.includes(a.status)) continue
        const m = resolvedModelFor(a.id, a.type, a.description, a.model)
        if (m !== '') syncReceipt(a.id, a.type, m, a.description)
      }
    }
    host.ui.invalidateStatusLine()
    redraw()
    return statusText()
  }

  const statusText = (): string =>
    `subagent-row: mode=${rowMode} (spawn receipts=${spawnReceipts.size}) · switch anytime with /subagent-row native|legacy|off`

  const dropBg = (taskId: string): void => {
    if (taskId === '') return
    for (const [key, w] of windows) if (w.taskId === taskId) windows.set(key, { ...w, end: Date.now() })
    if (bgTasks.delete(taskId)) redraw()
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
      const isWrapper = THIN_WRAPPERS.has((rawType || 'claude').toLowerCase())
      const lookupServed = (): void => {
        void readServedModel(host, call.input).then(model => {
          if (model === '') return
          setBounded(served, key, model)
          if (generic) {
            setBounded(served, agentKey('claude', desc), model)
            setBounded(served, agentKey('general-purpose', desc), model)
          }
          if (rowMode === 'native' && isWrapper) {
            for (const rec of spawnReceipts.values()) {
              if (rec.toolUseId !== '' && rec.toolUseId === call.id) {
                syncReceipt(rec.agentId, rec.subagentType, model, rec.description)
              }
            }
            host.ui.invalidateStatusLine()
          }
        })
      }
      if (rowMode === 'legacy' || isWrapper) {
        lookupServed()
        return
      }
      if (rowMode === 'off') return
      // Native mode skips the subprocess whenever `agent.spawn` fires; fall back only if no spawn receipt arrived.
      return () => {
        if (call.id === '' || !spawnedToolUses.has(call.id)) lookupServed()
      }
    }
    if (call.name !== 'Bash') return
    const windowKey = ++windowSeq
    windows.set(windowKey, { agentId: call.agentId ?? MAIN_LOOP, at: Date.now() })
    if (call.agentId === undefined) return out => closeWindow(windowKey, out.backgroundTaskId)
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
      closeWindow(windowKey, out.backgroundTaskId)
      if (detached) for (const id of idsIn(out.text)) if (!bound.has(id)) bound.set(id, agentId)
      if (isDispatch) for (const id of idsIn(out.text)) void learn(id, agentId)
      if (claim && !out.background) claims = claims.filter(c => c !== claim)
      if (!isDispatch && out.backgroundTaskId !== undefined && out.backgroundTaskId !== '') {
        bgTasks.set(out.backgroundTaskId, { id: out.backgroundTaskId, agentId, label: description || command, startedAt: Date.now() })
      }
      redraw()
    }
  }
  const refresh = async (rows: readonly TreeRow[], readOK: boolean, own: ReadonlySet<string>): Promise<void> => {
    latestRows = rows
    const cutoff = Date.now() - CLAIM_TTL_MS
    if (readOK) {
      const linked = linkClaims(rows, claims, bound)
      bound = linkWindows(rows, [...windows.values()], linked.bound, { session: getSession(), own }, Date.now())
      claims = linked.remaining
    }
    claims = claims.filter(c => c.at > cutoff)
    for (const [key, w] of windows) if ((w.end ?? w.at) <= cutoff) windows.delete(key)
    let agents: readonly AgentState[] | null = null
    try {
      agents = await host.agents.list()
    } catch {
      // with no agent list, linked dispatches fall back to the band
    }
    agentList = agents ?? []
    live = new Set(agentList.filter(a => !AGENT_ENDED.includes(a.status)).map(a => a.id))
    labels = lastLabels(rows, bound, labels, agents, Date.now())
    if (Date.now() - lastModeTouch >= MODE_TOUCH_MS) syncModeReceipt(rowMode)
    if (rowMode === 'native') {
      for (const a of agentList) {
        if (AGENT_ENDED.includes(a.status)) continue
        const m = resolvedModelFor(a.id, a.type, a.description, a.model)
        if (m !== '') syncReceipt(a.id, a.type, m, a.description)
      }
    }
    for (const [id, task] of bgTasks) {
      if (!live.has(task.agentId) || task.startedAt <= cutoff) bgTasks.delete(id)
    }
  }
  const onReset = (): void => {
    spawnReceipts.clear()
    spawnedToolUses.clear()
    writtenReceipts.clear()
    lastModeTouch = 0
  }
  return {
    watcher,
    onSpawn,
    onReset,
    onTaskDone: dropBg,
    labelAgentRow,
    setRowMode,
    rowModeStatus: statusText,
    refresh,
    shown: (): ReadonlySet<string> => {
      const ids = new Set<string>()
      for (const [id, agentId] of bound) if (live.has(agentId)) ids.add(id)
      return ids
    },
    rows: (rows: readonly TreeRow[], now: number) => {
      const child = agentChildRows(rows, bound, bgTasks, live, now)
      if (rowMode === 'off') return child
      const out: Record<string, readonly AgentRowLine[]> = { ...child }
      if (rowMode === 'legacy') {
        for (const a of agentList) {
          if (AGENT_ENDED.includes(a.status)) continue
          const model = resolvedModelFor(a.id, a.type, a.description, a.model)
          if (model !== '') out[a.id] = [{ text: model }, ...(child[a.id] ?? [])]
        }
        return out
      }
      const fallbackAgents = agentList.filter(a => resolvedModelFor(a.id, a.type, a.description, a.model) === '')
      const models = modelRows(served, fallbackAgents)
      for (const [id, model] of Object.entries(models)) out[id] = [...model.map(text => ({ text })), ...(child[id] ?? [])]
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

  const tracker = subagentTracker(host, redraw, () => session)
  const watching = host.tools.watch(tracker.watcher)
  const spawns = host.agents.onSpawn(tracker.onSpawn)
  const resets = host.session.onReset(tracker.onReset)
  const taskNotifications = host.session.onTaskNotification(id => tracker.onTaskDone(id))
  const agentRowLabels = host.ui.labelAgentRows(tracker.labelAgentRow)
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
      await tracker.refresh(rows, read.ok, new Set([...tracked.values()].map(t => t.id).filter(id => id !== '')))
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

  const handleRowMode = (arg: string): string => {
    const word = arg.trim().toLowerCase()
    if (word === '' || word === 'status') return tracker.rowModeStatus()
    const parsed = parseRowMode(word)
    if (parsed === null) return 'usage: /subagent-row [native|legacy|off|status]'
    return tracker.setRowMode(parsed)
  }

  const rowModeCmd = host.commands.register(
    {
      name: 'subagent-row',
      description: 'Switch subagent row display between native inline model, legacy child row, or off',
      argumentHint: '[native|legacy|off|status]',
    },
    async args => ({ text: handleRowMode(args) }),
  )

  const command = host.commands.register(
    {
      name: 'dispatch',
      description: 'Start a background dispatch, list, cancel, or toggle subagent row mode',
      argumentHint: '[list | cancel <id> | mode [native|legacy|off|status] | [--agent <id>] [--ability <a>] <task>]',
    },
    async args => {
      const trimmed = args.trim()
      if (trimmed === 'list' || trimmed === '') {
        const all = [...tracked.values()]
        return { text: all.length > 0 ? all.map(describe).join('\n') : 'dispatch: none started in this session' }
      }
      const modeMatch = /^mode(?:\s+(native|inline|legacy|child|off|stock|status))?$/i.exec(trimmed)
      if (modeMatch !== null) {
        return { text: handleRowMode(modeMatch[1] ?? '') }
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

  return disposeAll([
    command,
    rowModeCmd,
    poller,
    ageTicker,
    watching,
    spawns,
    resets,
    taskNotifications,
    agentRowLabels,
    messageLabels,
    cleanup,
  ])
}

export default dispatchSpawn
