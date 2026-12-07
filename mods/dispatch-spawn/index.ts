// dispatch-spawn: spawn background dispatches from the host UI and follow them through
// `claude-code agents dispatch --format stream`.
//
//   /dispatch [--agent <id>] [--tier <t>] [--ability <a>[=<via>]]... <task>   start one in the background
//   /dispatch list                                                            the ones this session started
//   /dispatch cancel <id>                                                     stop one
//
// Each stdout line is one JSON event carrying `schema`; lines with an unknown schema or no JSON are skipped,
// never guessed at. The `dispatch-spawn` band lists every running dispatch this session owns, however it was
// started (this command, a roster agent, a Bash call), read from `claude-code agents tree --format json`. A row is
// `<roster agent> <model id>: <task>`. The end of a `/dispatch` run is announced with a notice.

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
  type StreamHandle,
} from '../shared/host'

const EVENT_SCHEMAS = [1] as const
const TREE_SCHEMAS = [1] as const
const BAND_KEY = 'dispatch-spawn'
const POLL_MS = 5_000
const MAX_ROWS = 8
const VALUE_FLAGS: readonly string[] = ['--agent', '--tier', '--ability', '--workdir', '--effort']
const TERMINAL: readonly string[] = ['ok', 'failed', 'canceled', 'lost']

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
export const label = (agent: string, model: string, what: string): string =>
  `${agent || '?'} ${model || '?'}: ${clip(what.replace(/\s+/g, ' ').trim(), 80)}`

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

// The band: the running dispatches this session owns or started here, newest first, capped at MAX_ROWS.
// `now` is explicit so the same rows always render the same text.
export const bandLines = (
  rows: readonly TreeRow[],
  session: string,
  mine: ReadonlySet<string>,
  now: number,
): readonly string[] => {
  const live = rows
    .filter(r => r.status === 'running' && (mine.has(r.id) || (session !== '' && r.owner === session)))
    .sort((a, b) => b.startedAt - a.startedAt)
  const lines = live.slice(0, MAX_ROWS).map(r => {
    const age = r.startedAt > 0 ? ` ${formatAge(now - r.startedAt)}` : ''
    return `● ${label(r.agent, r.model, r.description || r.id)}${age}`
  })
  return live.length > MAX_ROWS ? [...lines, `… ${live.length - MAX_ROWS} more`] : lines
}

export const readRows = async (host: Host): Promise<readonly TreeRow[]> => {
  const doc = await runDocument(host, ['agents', 'tree', '--format', 'json'], TREE_SCHEMAS)
  return doc.ok ? rowsOf(doc.value) : []
}

const dispatchSpawn: Mod = host => {
  const tracked = new Map<string, Tracked>()
  let counter = 0
  let rows: readonly TreeRow[] = []
  let session = ''
  let polling = false

  // A spawn the tree has not listed yet still gets a row, so `/dispatch` shows at once.
  const redraw = (): void => {
    const mine = new Set([...tracked.values()].map(t => t.id).filter(id => id !== ''))
    const listed = new Set(rows.map(r => r.id))
    const fresh = [...tracked.values()].filter(t => !TERMINAL.includes(t.status) && !listed.has(t.id))
    const lines = [
      ...fresh.map(t => `● ${label(t.agent, t.model, t.lastText || t.task)}`),
      ...bandLines(rows, session, mine, Date.now()),
    ]
    host.ui.setBand(BAND_KEY, lines.length > 0 ? lines : null)
  }

  const poll = async (): Promise<void> => {
    if (polling) return
    polling = true
    try {
      if (session === '') session = await host.session.id()
      rows = await readRows(host)
    } catch {
      rows = []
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
    host.ui.notify(`dispatch ${describe(t)}`)
  }

  const spawn = async (request: SpawnRequest): Promise<Tracked> => {
    const argv = [await cliBinary(host), 'agents', 'dispatch', ...request.flags, '--format', 'stream', '--', request.task]
    counter++
    const t: Tracked = {
      key: `local-${counter}`,
      task: request.task,
      handle: host.process.stream(argv),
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
      for (const t of tracked.values()) if (!TERMINAL.includes(t.status)) t.handle.cancel()
      host.ui.setBand(BAND_KEY, null)
    },
  }

  return disposeAll([command, poller, cancelAll])
}

export default dispatchSpawn
