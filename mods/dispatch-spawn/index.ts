// dispatch-spawn: spawn background dispatches from the host UI and follow them through
// `claude-code agents dispatch --format stream`.
//
//   /dispatch [--agent <id>] [--tier <t>] [--ability <a>[=<via>]]... <task>   start one in the background
//   /dispatch list                                                            the ones this session started
//   /dispatch cancel <id>                                                     stop one
//
// Each stdout line is one JSON event carrying `schema`; lines with an unknown schema or no JSON are skipped,
// never guessed at. The `dispatch-spawn` band lists every running dispatch this session owns, however it was
// started (this command, a roster agent, a Bash call), read from
// `claude-code agents dashboard --tree --status running --owner <session> --format json`. A row is
// `● <roster agent> <model id>: <task> <age>`. The end of a `/dispatch` run is announced with a notice.
//
// A dispatch an engine subagent started is drawn in that subagent's own agent row instead, as the row's body
// `<roster agent> <model id>: <task> <age>`, and is left out of the band. The link is the subagent's Bash call:
// its `agentId`, the dispatch ids its commands and a `--background` launch print, and else the running record
// whose `time` is nearest the call, with the same `--agent` and a `description` found in the call's brief.

import {
  arr,
  cliBinary,
  disposeAll,
  errorText,
  isObject,
  num,
  parseDocument,
  runDocument,
  str,
  type Host,
  type JsonObject,
  type Mod,
  type Result,
  type CallWatcher,
  type StreamHandle,
} from '../shared/host'

const EVENT_SCHEMAS = [1] as const
const TREE_SCHEMAS = [1] as const
const BAND_KEY = 'dispatch-spawn'
const POLL_MS = 5_000
const MAX_ROWS = 8
const TASK_CLIP = 32
const VALUE_FLAGS: readonly string[] = ['--agent', '--tier', '--ability', '--workdir', '--effort']
const TERMINAL: readonly string[] = ['ok', 'failed', 'canceled', 'lost']
const AGENT_ENDED: readonly string[] = ['completed', 'failed', 'killed']
const DISPATCH_ID = /\b\d{8}T\d{6}\.\d{3}-[a-z0-9]+\b/g
const DISPATCH_CALL = /\bagents\s+dispatch\b/
const NAMING_CALL = /\bagents\s+(?:wait|result)\b/
// A record may be written a little before the engine raises the call, and a slow launch writes it late.
const CLAIM_EARLY_MS = 2_000
const CLAIM_LATE_MS = 120_000
const CLAIM_TTL_MS = 30 * 60_000

export type SpawnRequest = {
  readonly flags: readonly string[]
  readonly task: string
}

export type Tracked = {
  readonly key: string
  readonly task: string
  readonly handle: StreamHandle
  id: string
  status: string
  agent: string
  model: string
  tokensOut: number
  lastText: string
}

export type DispatchEvent = {
  readonly type: string
  readonly id: string
  readonly status: string
  readonly agent: string
  readonly model: string
  readonly tokensOut: number
  readonly text: string
  readonly error: string
}

// Split `/dispatch` arguments into the forwarded value flags and the task. Only VALUE_FLAGS are forwarded, so
// the task text can never smuggle another CLI flag in.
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
  if (task === '') return { ok: false, error: 'dispatch: no task given' }
  return { ok: true, value: { flags, task } }
}

// One stream line to an event, or null when the line is not a schema-checked JSON object.
export const eventOf = (line: string): DispatchEvent | null => {
  if (line.trim() === '') return null
  const doc = parseDocument(line, EVENT_SCHEMAS)
  if (!doc.ok) return null
  const e: JsonObject = doc.value
  const d = isObject(e['dispatch']) ? e['dispatch'] : {}
  const route = isObject(d['route']) ? d['route'] : {}
  const usage = isObject(d['usage']) ? d['usage'] : {}
  return {
    type: str(e['type']),
    id: str(d['id']) || str(e['id']),
    status: str(d['status']) || str(e['status']),
    agent: str(route['agent']),
    model: str(route['served']) || str(route['model']),
    tokensOut: num(usage['output_tokens']),
    text: str(e['text']),
    error: str(d['error']) || str(e['error']),
  }
}

const apply = (t: Tracked, e: DispatchEvent): void => {
  if (e.id) t.id = e.id
  if (e.status) t.status = e.status
  if (e.agent) t.agent = e.agent
  if (e.model) t.model = e.model
  if (e.tokensOut > 0) t.tokensOut = e.tokensOut
  if (e.text) t.lastText = e.text.split('\n').filter(l => l.trim() !== '').pop() ?? t.lastText
  if (e.error) t.lastText = e.error
}

const clip = (text: string, max: number): string => (text.length > max ? `${text.slice(0, max - 1)}…` : text)

// The one label form: the roster agent, then the model id, a colon and what the dispatch is doing.
// The roster agent and the served model id identify a row; the task is a short clip, enough to tell two rows apart.
export const label = (agent: string, model: string, what: string): string => {
  const task = clip(what.replace(/\s+/g, ' ').trim(), TASK_CLIP)
  return `${agent || '?'} ${model || '?'}${task !== '' ? `: ${task}` : ''}`
}

export const describe = (t: Tracked): string => {
  const out = t.tokensOut > 0 ? ` ${t.tokensOut} out` : ''
  return `${label(t.agent, t.model, t.lastText || t.task)} [${t.id || t.key} ${t.status}${out}]`
}

// One running dispatch from the tree document; `owner` is the host session that started it.
export type TreeRow = {
  readonly id: string
  readonly status: string
  readonly agent: string
  readonly model: string
  readonly description: string
  readonly owner: string
  readonly startedAt: number // epoch ms; 0 when the record has no time
}

const rowOf = (node: JsonObject): TreeRow | null => {
  const d = node['dispatch']
  if (!isObject(d)) return null
  const route = isObject(d['route']) ? d['route'] : {}
  const ms = Date.parse(str(d['time']))
  return {
    id: str(d['id']),
    status: str(d['status']),
    agent: str(route['agent']),
    model: str(route['served']) || str(route['model']) || str(d['reported_model']),
    description: str(d['description']),
    owner: str(d['owner']),
    startedAt: Number.isNaN(ms) ? 0 : ms,
  }
}

const walk = (node: unknown, out: TreeRow[]): void => {
  if (!isObject(node)) return
  const row = rowOf(node)
  if (row) out.push(row)
  for (const child of arr(node['children'])) walk(child, out)
}

// Every dispatch in the tree document, depth first; the document is the only input.
export const rowsOf = (doc: JsonObject): readonly TreeRow[] => {
  const rows: TreeRow[] = []
  for (const group of arr(doc['groups'])) {
    if (!isObject(group)) continue
    for (const root of arr(group['roots'])) walk(root, rows)
  }
  return rows
}

export const formatAge = (ms: number): string => {
  if (ms <= 0) return ''
  const s = Math.floor(ms / 1000)
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  return m < 60 ? `${m}m${String(s % 60).padStart(2, '0')}s` : `${Math.floor(m / 60)}h${String(m % 60).padStart(2, '0')}m`
}

// One dispatch row's text after the bullet: the label and the age since the record's `time`.
export const rowText = (r: TreeRow, now: number): string => {
  const age = r.startedAt > 0 ? ` ${formatAge(now - r.startedAt)}` : ''
  return `${label(r.agent, r.model, r.description || r.id)}${age}`
}

// The band: the running dispatches this session owns or started here, newest first, capped at MAX_ROWS; one an
// engine agent's row already shows (`shown`) is left out. `now` is explicit so the same rows render the same text.
export const bandLines = (
  rows: readonly TreeRow[],
  session: string,
  mine: ReadonlySet<string>,
  now: number,
  fresh: readonly string[] = [],
  shown: ReadonlySet<string> = new Set(),
): readonly string[] => {
  const live = rows
    .filter(r => r.status === 'running' && !shown.has(r.id))
    .filter(r => mine.has(r.id) || (session !== '' && r.owner === session))
    .sort((a, b) => b.startedAt - a.startedAt)
  // One cap over both sources, counted in dispatches: `fresh` rows are spawns the tree does not list yet.
  const all = [
    ...fresh,
    ...live.map(r => `● ${rowText(r, now)}`),
  ]
  return all.length > MAX_ROWS ? [...all.slice(0, MAX_ROWS), `… ${all.length - MAX_ROWS} more`] : all
}

// The CLI filters to this session's running rows, so the band reads a small document; with no session it reads
// every running row and bandLines keeps the ones spawned here.
export const readRows = async (host: Host, session: string): Promise<Result<readonly TreeRow[]>> => {
  const owner = session !== '' ? ['--owner', session] : []
  const args = ['agents', 'dashboard', '--tree', '--status', 'running', ...owner, '--format', 'json']
  const doc = await runDocument(host, args, TREE_SCHEMAS)
  return doc.ok ? { ok: true, value: rowsOf(doc.value) } : doc
}

// ---------------------------------------------------------------------------------------------------------
// Engine agent rows

// One engine agent's `agents dispatch` Bash call that no record is tied to yet; `text` is the command, whitespace
// folded, so a heredoc brief can be searched for the record's description.
export type Claim = {
  readonly agentId: string
  readonly at: number
  readonly agent: string
  readonly text: string
  open: boolean
}

const squash = (text: string): string => text.replace(/\s+/g, ' ').trim()

export const idsIn = (text: string): readonly string[] => [...new Set(text.match(DISPATCH_ID) ?? [])]

export const claimOf = (agentId: string, command: string, at: number): Claim => ({
  agentId,
  at,
  agent: /--agent[=\s]+([A-Za-z0-9_-]+)/.exec(command)?.[1] ?? '',
  text: squash(command),
  open: true,
})

// How far a running record is from a claim, or null when it cannot be the claim's: another agent, or outside the
// time window. A description missing from the brief (a `--brief <file>` call) ranks after every one found.
export const distance = (claim: Claim, row: TreeRow): number | null => {
  if (claim.agent !== '' && row.agent !== '' && claim.agent !== row.agent) return null
  if (row.startedAt === 0 || row.startedAt < claim.at - CLAIM_EARLY_MS || row.startedAt > claim.at + CLAIM_LATE_MS) {
    return null
  }
  const description = squash(row.description).replace(/…$/, '')
  const found = description === '' || claim.text.includes(description)
  return Math.abs(row.startedAt - claim.at) + (found ? 0 : CLAIM_EARLY_MS + CLAIM_LATE_MS)
}

// Ties records to engine agents: a link stands while its dispatch runs, and each open claim takes at most one
// unlinked running record, nearest first. Returns the links and the claims that took one.
export const link = (
  rows: readonly TreeRow[],
  claims: readonly Claim[],
  bound: ReadonlyMap<string, string>,
): { readonly bound: ReadonlyMap<string, string>; readonly taken: ReadonlySet<Claim> } => {
  const running = rows.filter(r => r.status === 'running')
  const ids = new Set(running.map(r => r.id))
  const next = new Map([...bound].filter(([id]) => ids.has(id)))
  const pairs: { readonly claim: Claim; readonly id: string; readonly d: number }[] = []
  for (const claim of claims) {
    if (!claim.open) continue
    for (const row of running) {
      const d = next.has(row.id) ? null : distance(claim, row)
      if (d !== null) pairs.push({ claim, id: row.id, d })
    }
  }
  const taken = new Set<Claim>()
  for (const p of pairs.sort((a, b) => a.d - b.d)) {
    if (taken.has(p.claim) || next.has(p.id)) continue
    taken.add(p.claim)
    next.set(p.id, p.claim.agentId)
  }
  return { bound: next, taken }
}

// The body each live engine agent's row shows: its newest running dispatch, then how many more it runs.
export const agentBodies = (
  rows: readonly TreeRow[],
  bound: ReadonlyMap<string, string>,
  live: ReadonlySet<string>,
  now: number,
): Readonly<Record<string, string>> => {
  const by = new Map<string, TreeRow[]>()
  for (const r of rows) {
    const agentId = bound.get(r.id)
    if (r.status !== 'running' || agentId === undefined || !live.has(agentId)) continue
    by.set(agentId, [...(by.get(agentId) ?? []), r])
  }
  const out: Record<string, string> = {}
  for (const [agentId, own] of by) {
    const [newest, ...rest] = [...own].sort((a, b) => b.startedAt - a.startedAt)
    if (newest) out[agentId] = `${rowText(newest, now)}${rest.length > 0 ? ` +${rest.length} more` : ''}`
  }
  return out
}

// The dim row the band shows in place of the tree's rows when the read failed.
export const readFailure = (reason: string): string => `dispatch: could not read the tree: ${clip(reason, 120)}`

// The links between this session's engine agents and the dispatches they run; `refresh` runs after each tree read.
type Linker = {
  readonly watcher: CallWatcher
  refresh(rows: readonly TreeRow[], read: boolean): Promise<void>
  shown(): ReadonlySet<string>
  bodies(rows: readonly TreeRow[], now: number): Readonly<Record<string, string>>
}

const linker = (host: Host, redraw: () => void): Linker => {
  let claims: readonly Claim[] = []
  let bound: ReadonlyMap<string, string> = new Map()
  let live: ReadonlySet<string> = new Set()
  const name = (id: string, agentId: string): void => {
    if (!bound.has(id)) bound = new Map([...bound, [id, agentId]])
  }
  // Only a subagent's Bash call: the main loop has no agent row, so its dispatches stay in the band.
  const watcher: CallWatcher = call => {
    if (call.name !== 'Bash' || call.agentId === undefined) return
    const agentId = call.agentId
    const command = isObject(call.input) ? str(call.input['command']) : ''
    if (NAMING_CALL.test(command)) for (const id of idsIn(command)) name(id, agentId)
    if (!DISPATCH_CALL.test(command)) return
    const claim = claimOf(agentId, command, Date.now())
    claims = [...claims, claim]
    const detached = /--background\b/.test(command)
    return out => {
      // A foreground run's output may name other dispatches; only a `--background` launch prints its own id.
      if (detached) for (const id of idsIn(out.text)) name(id, agentId)
      if (!out.background) claim.open = false
      redraw()
    }
  }
  const refresh = async (rows: readonly TreeRow[], read: boolean): Promise<void> => {
    const now = Date.now()
    if (read) {
      const linked = link(rows, claims, bound)
      bound = linked.bound
      for (const c of linked.taken) c.open = false
    }
    claims = claims.filter(c => c.open && c.at > now - CLAIM_TTL_MS)
    try {
      live = new Set((await host.agents.list()).filter(a => !AGENT_ENDED.includes(a.status)).map(a => a.id))
    } catch {
      live = new Set() // with no agent list every dispatch goes back to the band, never out of sight
    }
  }
  return {
    watcher,
    refresh,
    shown: () => new Set([...bound].filter(([, agentId]) => live.has(agentId)).map(([id]) => id)),
    bodies: (rows, now) => agentBodies(rows, bound, live, now),
  }
}

const dispatchSpawn: Mod = host => {
  const tracked = new Map<string, Tracked>()
  let counter = 0
  let rows: readonly TreeRow[] = []
  let failure = ''
  let session = ''
  let polling = false
  let disposed = false
  const links = linker(host, () => redraw())
  const watching = host.tools.watch(links.watcher)

  // A spawn the tree has not listed yet still gets a row, so `/dispatch` shows at once.
  const redraw = (): void => {
    if (disposed) return
    const mine = new Set([...tracked.values()].map(t => t.id).filter(id => id !== ''))
    const listed = new Set(rows.map(r => r.id))
    const fresh = [...tracked.values()].filter(t => !TERMINAL.includes(t.status) && !listed.has(t.id))
    const spawned = fresh.map(t => `● ${label(t.agent, t.model, t.lastText || t.task)}`)
    const now = Date.now()
    const lines =
      failure !== ''
        ? [...spawned.slice(0, MAX_ROWS), readFailure(failure)]
        : bandLines(rows, session, mine, now, spawned, links.shown())
    host.ui.setBand(BAND_KEY, lines.length > 0 ? lines : null)
    // A failed read gives every row back to the engine's own text rather than a stale or empty body.
    const bodies = failure !== '' ? {} : links.bodies(rows, now)
    host.ui.setAgentRows(BAND_KEY, Object.keys(bodies).length > 0 ? bodies : null)
  }

  // The session is read each poll because a `/clear` goes on under a new session id.
  const poll = async (): Promise<void> => {
    if (polling || disposed) return
    polling = true
    try {
      session = await host.session.id()
      const read = await readRows(host, session)
      rows = read.ok ? read.value : []
      failure = read.ok ? '' : read.error
      await links.refresh(rows, read.ok)
    } catch (err) {
      rows = []
      failure = errorText(err)
    } finally {
      polling = false
    }
    redraw()
  }
  const poller = host.timers.every(POLL_MS, () => void poll())
  void poll()

  const follow = async (t: Tracked): Promise<void> => {
    try {
      for await (const line of t.handle.lines) {
        const e = eventOf(line)
        if (!e) continue
        apply(t, e)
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
    redraw()
    if (!disposed) host.ui.notify(`dispatch ${describe(t)}`)
  }

  const spawn = async (request: SpawnRequest): Promise<Tracked> => {
    const argv = [await cliBinary(host), 'agents', 'dispatch', ...request.flags, '--format', 'stream', '--', request.task]
    // The host gives a child no session variable; the record's owner, which the band filters on, is read from it.
    const owner = await host.session.id()
    counter++
    const t: Tracked = {
      key: `local-${counter}`,
      task: request.task,
      handle: host.process.stream(argv, { env: { CLAUDE_CODE_SESSION_ID: owner } }),
      id: '',
      status: 'starting',
      agent: '',
      model: '',
      tokensOut: 0,
      lastText: '',
    }
    tracked.set(t.key, t)
    redraw()
    void follow(t)
    return t
  }

  const find = (ref: string): Tracked | undefined =>
    tracked.get(ref) ?? [...tracked.values()].find(t => t.id === ref)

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
        const t = find(cancel[1])
        if (!t) return { text: `dispatch: no dispatch ${cancel[1]} started in this session` }
        if (TERMINAL.includes(t.status)) return { text: `dispatch: ${t.id || t.key} already ${t.status}` }
        t.handle.cancel()
        return { text: `dispatch: cancel sent to ${t.id || t.key}` }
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

  const cancelAll = {
    dispose(): void {
      disposed = true
      for (const t of tracked.values()) if (!TERMINAL.includes(t.status)) t.handle.cancel()
      host.ui.setBand(BAND_KEY, null)
      host.ui.setAgentRows(BAND_KEY, null)
    },
  }

  return disposeAll([command, poller, watching, cancelAll])
}

export default dispatchSpawn
