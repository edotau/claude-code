// agents-band: a live status band for the dispatches in flight, read from `claude-code agents tree --format json`.
// The band is opt-in: loading the mod registers `/band`; nothing polls until `/band on`.

import {
  arr,
  disposeAll,
  errorText,
  isObject,
  num,
  runDocument,
  str,
  type Disposable,
  type Host,
  type JsonObject,
  type Mod,
  type Result,
} from '../shared/host'

const TREE_SCHEMAS = [1] as const
const BAND_KEY = 'agents-band'
const POLL_MS = 2_000
const MAX_ROWS = 6

export type DispatchStatus = 'running' | 'ok' | 'failed' | 'canceled' | 'lost'

export type BandRow = {
  readonly id: string
  readonly depth: number
  readonly status: DispatchStatus | 'unknown'
  readonly agent: string
  readonly model: string
  readonly lane: string
  readonly startedAt: number // epoch ms; 0 when the record has no time
  readonly tokensIn: number
  readonly tokensOut: number
}

export type Snapshot = {
  readonly rows: readonly BandRow[]
  readonly running: number
  readonly lost: number
  readonly issues: number
}

const STATUSES: readonly string[] = ['running', 'ok', 'failed', 'canceled', 'lost']

const statusOf = (value: unknown): BandRow['status'] => {
  const s = str(value)
  return STATUSES.includes(s) ? (s as DispatchStatus) : 'unknown'
}

const timeOf = (value: unknown): number => {
  const ms = Date.parse(str(value))
  return Number.isNaN(ms) ? 0 : ms
}

const rowOf = (node: JsonObject): BandRow | null => {
  const d = node['dispatch']
  if (!isObject(d)) return null
  const route = isObject(d['route']) ? d['route'] : {}
  const trace = isObject(d['trace']) ? d['trace'] : {}
  const usage = isObject(d['usage']) ? d['usage'] : {}
  return {
    id: str(d['id']),
    depth: num(node['depth']),
    status: statusOf(d['status']),
    agent: str(route['agent'], '?'),
    model: str(route['model']) || str(d['reported_model']),
    lane: str(trace['lane']),
    startedAt: timeOf(d['time']),
    tokensIn: num(usage['input_tokens']) + num(usage['cache_read_tokens']),
    tokensOut: num(usage['output_tokens']),
  }
}

const walk = (node: unknown, out: BandRow[]): void => {
  if (!isObject(node)) return
  const row = rowOf(node)
  if (row) out.push(row)
  for (const child of arr(node['children'])) walk(child, out)
}

// Flatten every group's roots into depth-first rows; the tree document is the only input.
export const snapshotOf = (doc: JsonObject): Snapshot => {
  const rows: BandRow[] = []
  for (const group of arr(doc['groups'])) {
    if (!isObject(group)) continue
    for (const root of arr(group['roots'])) walk(root, rows)
  }
  return {
    rows,
    running: rows.filter(r => r.status === 'running').length,
    lost: rows.filter(r => r.status === 'lost').length,
    issues: arr(doc['issues']).length,
  }
}

export const formatDuration = (ms: number): string => {
  if (ms <= 0) return '-'
  const s = Math.floor(ms / 1000)
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m}m${String(s % 60).padStart(2, '0')}s`
  return `${Math.floor(m / 60)}h${String(m % 60).padStart(2, '0')}m`
}

export const formatTokens = (n: number): string => {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}k`
  return String(n)
}

const MARK: Readonly<Record<BandRow['status'], string>> = {
  running: '●',
  ok: '✓',
  failed: '✗',
  canceled: '−',
  lost: '?',
  unknown: '·',
}

// Render the band: a summary line, then the running and lost dispatches (newest first), capped at MAX_ROWS.
// `now` is explicit so the same snapshot always renders the same text.
export const render = (snap: Snapshot, now: number): readonly string[] => {
  const live = snap.rows
    .filter(r => r.status === 'running' || r.status === 'lost')
    .sort((a, b) => b.startedAt - a.startedAt)
  if (live.length === 0 && snap.issues === 0) return []
  const head = [`agents: ${snap.running} running`]
  if (snap.lost > 0) head.push(`${snap.lost} lost`)
  if (snap.issues > 0) head.push(`${snap.issues} unreadable`)
  const lines = [head.join(' · ')]
  for (const r of live.slice(0, MAX_ROWS)) {
    const indent = '  '.repeat(Math.min(r.depth, 3))
    const who = r.model ? `${r.agent}/${r.model}` : r.agent
    const lane = r.lane ? ` [${r.lane}]` : ''
    const age = r.status === 'running' ? formatDuration(now - r.startedAt) : 'lost'
    lines.push(
      `${indent}${MARK[r.status]} ${r.id} ${who}${lane} ${age} ` +
        `${formatTokens(r.tokensIn)}↓ ${formatTokens(r.tokensOut)}↑`,
    )
  }
  if (live.length > MAX_ROWS) lines.push(`  … ${live.length - MAX_ROWS} more`)
  return lines
}

export const readTree = async (host: Host): Promise<Result<Snapshot>> => {
  const doc = await runDocument(host, ['agents', 'tree', '--format', 'json'], TREE_SCHEMAS)
  return doc.ok ? { ok: true, value: snapshotOf(doc.value) } : doc
}

const agentsBand: Mod = host => {
  let poller: Disposable | null = null
  let inFlight = false

  const refresh = async (): Promise<void> => {
    if (inFlight) return
    inFlight = true
    try {
      const snap = await readTree(host)
      host.ui.setBand(BAND_KEY, snap.ok ? render(snap.value, Date.now()) : [`agents: ${snap.error}`])
    } catch (err) {
      host.ui.setBand(BAND_KEY, [`agents: ${errorText(err)}`])
    } finally {
      inFlight = false
    }
  }

  const stop = (): void => {
    poller?.dispose()
    poller = null
    host.ui.setBand(BAND_KEY, null)
  }

  const start = (): void => {
    if (poller) return
    poller = host.timers.every(POLL_MS, () => void refresh())
    void refresh()
  }

  const command = host.commands.register(
    { name: 'band', description: 'Show or hide the live dispatch band', argumentHint: '[on|off|status]' },
    async args => {
      const word = args.trim().split(/\s+/)[0] || 'status'
      if (word === 'on') {
        start()
        return { text: 'agents band: on' }
      }
      if (word === 'off') {
        stop()
        return { text: 'agents band: off' }
      }
      if (word === 'status') {
        const snap = await readTree(host)
        if (!snap.ok) return { text: `agents band: ${snap.error}` }
        const lines = render(snap.value, Date.now())
        return { text: lines.length > 0 ? lines.join('\n') : 'agents: nothing running' }
      }
      return { text: `agents band: unknown argument "${word}" (want on, off or status)` }
    },
  )

  return disposeAll([command, { dispose: stop }])
}

export default agentsBand
