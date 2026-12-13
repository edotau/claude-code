// slash-usage: the `/route-usage` command, rendered from `claude-code usage --cost --format json`, and a usage panel
// that shows a slash command's argument hint and description while the prompt starts with its name.
//
// Expected document (schema 1): `{schema, usage, spend, rollups: [{key: {agent, provider, model, ...}, usage, spend}]}`
// where `usage` uses meter.Usage field names and `spend` uses meter.Spend (`usd_micros`, `shadow_micros`,
// `estimated`). The older `{rows: [{agent, provider, model, usage, spend}], total?}` shape is still read.
// Unknown fields are ignored; rollups differing only by day, profile or billing fold into one row.

import {
  arr,
  bool,
  disposeAll,
  isObject,
  num,
  runDocument,
  str,
  type CommandUsage,
  type Disposable,
  type Host,
  type JsonObject,
  type Mod,
  type Result,
  type ToolCall,
} from '../shared/host'

const USAGE_SCHEMAS = [1] as const

export type Tokens = {
  readonly input: number
  readonly output: number
  readonly cacheRead: number
  readonly cacheWrite: number
  readonly calls: number
}

export type Cost = {
  readonly usdMicros: number
  readonly shadowMicros: number
  readonly estimated: boolean
}

export type UsageRow = {
  readonly label: string
  readonly tokens: Tokens
  readonly cost: Cost
}

export type UsageReport = {
  readonly window: string
  readonly rows: readonly UsageRow[]
  readonly total: UsageRow
}

const tokensOf = (value: unknown): Tokens => {
  const u = isObject(value) ? value : {}
  return {
    input: num(u['input_tokens']),
    output: num(u['output_tokens']),
    cacheRead: num(u['cache_read_tokens']),
    cacheWrite: num(u['cache_creation_tokens']),
    calls: num(u['calls']),
  }
}

const costOf = (value: unknown): Cost => {
  const s = isObject(value) ? value : {}
  return { usdMicros: num(s['usd_micros']), shadowMicros: num(s['shadow_micros']), estimated: bool(s['estimated']) }
}

const labelOf = (r: JsonObject): string => {
  const row = isObject(r['key']) ? r['key'] : r
  const agent = str(row['agent'])
  const provider = str(row['provider'])
  const model = str(row['model'])
  const route = [agent, provider].filter(p => p !== '').join('@')
  return [route, model].filter(p => p !== '').join(' ') || str(r['label'], '(unlabelled)')
}

const sum = (rows: readonly UsageRow[]): UsageRow => ({
  label: 'total',
  tokens: {
    input: rows.reduce((n, r) => n + r.tokens.input, 0),
    output: rows.reduce((n, r) => n + r.tokens.output, 0),
    cacheRead: rows.reduce((n, r) => n + r.tokens.cacheRead, 0),
    cacheWrite: rows.reduce((n, r) => n + r.tokens.cacheWrite, 0),
    calls: rows.reduce((n, r) => n + r.tokens.calls, 0),
  },
  cost: {
    usdMicros: rows.reduce((n, r) => n + r.cost.usdMicros, 0),
    shadowMicros: rows.reduce((n, r) => n + r.cost.shadowMicros, 0),
    estimated: rows.some(r => r.cost.estimated),
  },
})

// Rollups are keyed per day, profile and billing too, so several can share one label.
const foldByLabel = (rows: readonly UsageRow[]): readonly UsageRow[] => {
  const groups = new Map<string, UsageRow[]>()
  for (const row of rows) groups.set(row.label, [...(groups.get(row.label) ?? []), row])
  return [...groups].map(([label, group]) => ({ ...sum(group), label }))
}

const totalOf = (doc: JsonObject, rows: readonly UsageRow[]): UsageRow => {
  const total = isObject(doc['total']) ? doc['total'] : isObject(doc['usage']) ? doc : null
  return total ? { label: 'total', tokens: tokensOf(total['usage']), cost: costOf(total['spend']) } : sum(rows)
}

export const reportOf = (doc: JsonObject): UsageReport => {
  const source = Array.isArray(doc['rollups']) ? doc['rollups'] : doc['rows']
  const rows = foldByLabel(
    arr(source)
      .filter(isObject)
      .map(r => ({ label: labelOf(r), tokens: tokensOf(r['usage']), cost: costOf(r['spend']) })),
  )
  return { window: str(doc['window']), rows, total: totalOf(doc, rows) }
}

export const formatUSD = (micros: number): string => {
  const usd = micros / 1_000_000
  return usd >= 100 ? `$${usd.toFixed(0)}` : usd >= 1 ? `$${usd.toFixed(2)}` : `$${usd.toFixed(4)}`
}

const compact = (n: number): string =>
  n >= 1_000_000 ? `${(n / 1_000_000).toFixed(1)}M` : n >= 1_000 ? `${(n / 1_000).toFixed(1)}k` : String(n)

// Billed cost first; a shadow (list-price) cost shows when nothing was billed, e.g. a subscription login.
const costText = (c: Cost): string => {
  const mark = c.estimated ? '~' : ''
  if (c.usdMicros > 0) return `${mark}${formatUSD(c.usdMicros)}`
  if (c.shadowMicros > 0) return `${mark}${formatUSD(c.shadowMicros)} shadow`
  return '-'
}

const cells = (r: UsageRow): readonly string[] => [
  r.label,
  compact(r.tokens.input),
  compact(r.tokens.output),
  compact(r.tokens.cacheRead),
  r.tokens.calls > 0 ? String(r.tokens.calls) : '-',
  costText(r.cost),
]

const HEADER = ['ROUTE', 'IN', 'OUT', 'CACHE', 'CALLS', 'COST'] as const

export const render = (report: UsageReport): string => {
  if (report.rows.length === 0) return report.window ? `usage (${report.window}): no usage recorded` : 'usage: no usage recorded'
  const table = [HEADER as readonly string[], ...report.rows.map(cells), cells(report.total)]
  const widths = HEADER.map((_, i) => Math.max(...table.map(row => (row[i] ?? '').length)))
  const line = (row: readonly string[]): string =>
    row.map((cell, i) => (i === 0 ? cell.padEnd(widths[i] ?? 0) : cell.padStart(widths[i] ?? 0))).join('  ')
  const out = table.map(line)
  out.splice(out.length - 1, 0, widths.map(w => '-'.repeat(w)).join('  '))
  return report.window ? [`usage (${report.window})`, ...out].join('\n') : out.join('\n')
}

export const readUsage = async (host: Host, extra: readonly string[]): Promise<Result<UsageReport>> => {
  const doc = await runDocument(host, ['usage', '--cost', ...extra, '--format', 'json'], USAGE_SCHEMAS)
  return doc.ok ? { ok: true, value: reportOf(doc.value) } : doc
}

// Only flag-shaped words are forwarded (e.g. `--since 7d`), so free text cannot become a subcommand.
export const forwardedArgs = (args: string): readonly string[] => {
  const words = args.trim().split(/\s+/).filter(w => w !== '')
  return words[0]?.startsWith('--') ? words : []
}

// CLIs where `<cmd> help [topic]` invokes a help subcommand rather than reading a file named `help`.
const HELP_SUBCOMMAND_CLIS: ReadonlySet<string> = new Set([
  'go',
  'git',
  'gh',
  'cargo',
  'npm',
  'pnpm',
  'yarn',
  'docker',
  'kubectl',
  'helm',
  'terraform',
  'uv',
  'pip',
  'brew',
  'mise',
  'claude',
  'claude-code',
  'codex',
  'copilot',
  'gemini',
  'opencode',
  'rtk',
  'tailscale',
  'databricks',
])

const SUBCOMMAND_WORD = /^[a-z0-9][a-z0-9_-]{0,31}$/

// Commands whose -h flag means human-readable, dereference, no-filename, or host rather than usage help.
const NON_HELP_H: ReadonlySet<string> = new Set([
  'ls',
  'du',
  'df',
  'free',
  'sort',
  'lsblk',
  'tar',
  'grep',
  'egrep',
  'fgrep',
  'chown',
  'chgrp',
  'chmod',
  'psql',
  'mysql',
  'redis-cli',
  'rsync',
])
const WRAPPERS: ReadonlySet<string> = new Set(['env', 'command', 'builtin', 'time', 'nohup'])
const ENV_ASSIGN = /^[A-Za-z_][A-Za-z0-9_]*=/

const baseOf = (token: string): string => {
  const slash = token.lastIndexOf('/')
  return slash >= 0 ? token.slice(slash + 1) : token
}

// Peels leading KEY=VAL assignments, transparent wrappers, and `rtk` when wrapping another command.
const unwrapTokens = (words: readonly string[]): readonly string[] => {
  let i = 0
  while (i < words.length) {
    const w = words[i] ?? ''
    if (ENV_ASSIGN.test(w)) {
      i++
      continue
    }
    if (WRAPPERS.has(baseOf(w))) {
      i++
      while (i < words.length && (words[i] ?? '').startsWith('-')) i++
      continue
    }
    break
  }
  const rest = words.slice(i)
  if (baseOf(rest[0] ?? '') === 'rtk' && rest.length > 1) {
    const next = rest[1] ?? ''
    if (next !== '-h' && next !== '--help' && next !== 'help') {
      let j = 1
      while (j < rest.length && (rest[j] ?? '').startsWith('-')) j++
      if (j < rest.length) return rest.slice(j)
    }
  }
  return rest
}

// Reports whether a Bash tool call is a single unpiped CLI help invocation (`-h`, `--help`, `help <topic>`).
export const isHelpBashCall = (call: ToolCall): boolean => {
  if (call.name !== 'Bash' || !isObject(call.input)) return false
  const cmd = str(call.input['command']).trim()
  if (cmd === '' || /[|;&\n]/.test(cmd)) return false
  const words = unwrapTokens(cmd.split(/\s+/).filter(w => w !== '' && !/^\d?>&?\d?$/.test(w)))
  const base = baseOf(words[0] ?? '')
  if (base === '') return false
  if (base === 'help') return true
  if (words[1] === 'help' && HELP_SUBCOMMAND_CLIS.has(base)) return true
  const rest = words.slice(1)
  if (rest.length === 0) return false
  const last = rest[rest.length - 1] ?? ''
  if (last !== '--help' && (last !== '-h' || NON_HELP_H.has(base))) return false
  return rest.slice(0, -1).every(arg => SUBCOMMAND_WORD.test(arg))
}

// ---------------------------------------------------------------------------------------------------------
// Usage panel

const USAGE_BAND = 'slash-usage'
const DESCRIPTION_CELLS = 120
const COMMAND_HEAD = /^\/([A-Za-z0-9][\w:.-]*)(?=\s|$)/

// The command a draft starts with (`/name` or `/name args`); '' when the draft is not a slash command.
export const commandOf = (text: string): string => COMMAND_HEAD.exec(text)?.[1] ?? ''

// The hint line, then the description's first line clipped so the band stays one row per line.
export const usageLines = (usage: CommandUsage): readonly string[] => {
  const head = `/${usage.name} ${usage.argumentHint ?? '(no arguments declared)'}`
  const about = usage.description.trim().split('\n')[0] ?? ''
  const clipped = about.length > DESCRIPTION_CELLS ? `${about.slice(0, DESCRIPTION_CELLS - 1)}…` : about
  return clipped === '' ? [head] : [head, `  ${clipped}`]
}

// Redraws only when the leading command changes; a lookup that a later edit overtook is dropped.
const usagePanel = (host: Host): Disposable => {
  let shown = ''
  let seq = 0
  const show = async (name: string): Promise<void> => {
    if (name === shown) return
    shown = name
    const mine = ++seq
    const usage = name === '' ? null : await host.commands.describe(name).catch(() => null)
    if (mine === seq) host.ui.setBand(USAGE_BAND, usage === null ? null : usageLines(usage), 'prompt')
  }
  const watch = host.prompt.watch(change => void show(commandOf(change.text)))
  return {
    dispose() {
      watch.dispose()
      host.ui.setBand(USAGE_BAND, null, 'prompt')
    },
  }
}

const slashUsage: Mod = host => {
  const command = host.commands.register(
    { name: 'route-usage', description: 'Token usage and cost by route', argumentHint: '[--since <dur>]' },
    async args => {
      const report = await readUsage(host, forwardedArgs(args))
      return { text: report.ok ? render(report.value) : `usage: ${report.error}` }
    },
  )
  const dimmer = host.ui.dimToolOutputs(isHelpBashCall)
  return disposeAll([command, dimmer, usagePanel(host)])
}

export default slashUsage
