// slash-usage: /route-usage and /dbx commands, collapsed help dimming, and mid-prompt slash hints and typeahead.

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
  type PromptSuggestion,
  type PromptToken,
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

type MutableUsage = {
  label: string
  input: number
  output: number
  cacheRead: number
  cacheWrite: number
  calls: number
  usdMicros: number
  shadowMicros: number
  estimated: boolean
}

const toUsageRow = (acc: MutableUsage): UsageRow => ({
  label: acc.label,
  tokens: {
    input: acc.input,
    output: acc.output,
    cacheRead: acc.cacheRead,
    cacheWrite: acc.cacheWrite,
    calls: acc.calls,
  },
  cost: {
    usdMicros: acc.usdMicros,
    shadowMicros: acc.shadowMicros,
    estimated: acc.estimated,
  },
})

const addUsage = (acc: MutableUsage, row: UsageRow): void => {
  acc.input += row.tokens.input
  acc.output += row.tokens.output
  acc.cacheRead += row.tokens.cacheRead
  acc.cacheWrite += row.tokens.cacheWrite
  acc.calls += row.tokens.calls
  acc.usdMicros += row.cost.usdMicros
  acc.shadowMicros += row.cost.shadowMicros
  if (row.cost.estimated) acc.estimated = true
}

const sum = (rows: readonly UsageRow[]): UsageRow => {
  const acc: MutableUsage = {
    label: 'total',
    input: 0,
    output: 0,
    cacheRead: 0,
    cacheWrite: 0,
    calls: 0,
    usdMicros: 0,
    shadowMicros: 0,
    estimated: false,
  }
  for (let i = 0; i < rows.length; i++) {
    const row = rows[i]
    if (row !== undefined) addUsage(acc, row)
  }
  return toUsageRow(acc)
}

// Rollups are keyed per day, profile and billing too, so several can share one label.
const foldByLabel = (rows: readonly UsageRow[]): readonly UsageRow[] => {
  const groups = new Map<string, MutableUsage>()
  for (let i = 0; i < rows.length; i++) {
    const row = rows[i]
    if (row === undefined) continue
    let acc = groups.get(row.label)
    if (acc === undefined) {
      acc = {
        label: row.label,
        input: 0,
        output: 0,
        cacheRead: 0,
        cacheWrite: 0,
        calls: 0,
        usdMicros: 0,
        shadowMicros: 0,
        estimated: false,
      }
      groups.set(row.label, acc)
    }
    addUsage(acc, row)
  }
  const out: UsageRow[] = []
  for (const acc of groups.values()) out.push(toUsageRow(acc))
  return out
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

const unwrapBashWords = (call: ToolCall): readonly string[] | null => {
  if (call.name !== 'Bash' || !isObject(call.input)) return null
  const cmd = str(call.input['command']).trim()
  if (cmd === '' || /[|;&\n]/.test(cmd)) return null
  return unwrapTokens(cmd.split(/\s+/).filter(w => w !== '' && !/^\d?>&?\d?$/.test(w)))
}

const isHelpWords = (words: readonly string[]): boolean => {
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

// Reports whether a Bash tool call is a single unpiped CLI help invocation (`-h`, `--help`, `help <topic>`).
export const isHelpBashCall = (call: ToolCall): boolean => {
  const words = unwrapBashWords(call)
  return words !== null && isHelpWords(words)
}

// Reports whether a Bash tool call is a single unpiped read-only verification command whose passing output can dim.
const isMechanicalVerifyWords = (words: readonly string[]): boolean => {
  const base = baseOf(words[0] ?? '')
  const sub = words[1] ?? ''
  const sub2 = words[2] ?? ''
  if (base === 'gofmt' && words.includes('-l')) return true
  if (base === 'go' && sub === 'vet') return true
  if (base === 'golangci-lint' && sub === 'run') return true
  if (base === 'mdsmith' && sub === 'check') return true
  if (base === 'tsc' && words.includes('--noEmit')) return true
  if (base === 'claude-code' && sub === 'graph' && sub2 === 'check') return true
  if (base === 'claude-code' && sub === 'review' && (sub2 === 'simplify' || sub2 === 'verify')) return true
  return false
}

export const isDimmedBashCall = (call: ToolCall): boolean => {
  const words = unwrapBashWords(call)
  return words !== null && (isHelpWords(words) || isMechanicalVerifyWords(words))
}

const DBX_SCHEMAS = [1] as const
const CAPS_SCHEMAS = [1] as const
const SAFE_ARG = /^[A-Za-z0-9_./:@-]+$/

const parseDbxArgs = (args: string): { readonly argv: readonly string[] } | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  const start = tokens[0] === 'check' ? 1 : 0
  const flags: string[] = ['databricks', 'check', '--no-import']
  let discover = false
  for (let i = start; i < tokens.length; i++) {
    const token = tokens[i] ?? ''
    if (token === '--discover') discover = true
    else if (token === '--refresh' || token === '--all' || token === '--full') flags.push(token)
    else if (token === '--profile' || token === '-p') {
      const val = tokens[++i] ?? ''
      if (!SAFE_ARG.test(val)) return { error: `--profile wants a profile name, got '${val}'` }
      flags.push('--profile', val)
    } else if (token.startsWith('--profile=')) {
      const val = token.slice('--profile='.length)
      if (!SAFE_ARG.test(val)) return { error: `--profile wants a profile name, got '${val}'` }
      flags.push('--profile', val)
    } else return { error: `unknown option '${token}'` }
  }
  if (!discover) flags.push('--no-discover')
  flags.push('--format', 'json')
  return { argv: flags }
}

const renderDbxCheck = (doc: JsonObject): string => {
  const profiles = arr(doc['profiles']).filter(isObject)
  if (profiles.length === 0) return 'dbx: no configured Databricks profiles'
  const lines = ['PROFILE  SP     OAUTH  SERVING  GATEWAY  STATUS']
  for (const p of profiles) {
    const sp = isObject(p['sp']) ? str(p['sp']['health'], '-') : '-'
    const oauth = isObject(p['user_oauth']) ? str(p['user_oauth']['health'], '-') : '-'
    const serving = `${num(p['ready_endpoints'])}/${num(p['total_endpoints'])}`
    const gateway = `${num(p['gateway_ready'])}/${num(p['gateway_endpoints'])}`
    lines.push(
      `${str(p['profile'], '?').padEnd(8)} ${sp.padEnd(6)} ${oauth.padEnd(6)} ${serving.padEnd(8)} ${gateway.padEnd(8)} ${str(p['health'], '?')}`,
    )
  }
  return lines.join('\n')
}

const parseCapsArgs = (args: string): { readonly argv: readonly string[] } | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  const flags: string[] = ['review', 'simplify']
  const paths: string[] = []
  for (let i = 0; i < tokens.length; i++) {
    const token = tokens[i] ?? ''
    if (token === '--base' || token.startsWith('--base=')) {
      const ref = token === '--base' ? (tokens[++i] ?? '') : token.slice('--base='.length)
      if (!SAFE_ARG.test(ref)) return { error: `--base wants a git ref, got '${ref}'` }
      flags.push('--base', ref)
    } else if (token.startsWith('-')) return { error: `unknown option '${token}'` }
    else if (SAFE_ARG.test(token)) paths.push(token)
    else return { error: `invalid path '${token}'` }
  }
  return { argv: [...flags, ...paths, '--format', 'json'] }
}

const renderCaps = (doc: JsonObject): string => {
  const files = arr(doc['files']).length
  const findings = arr(doc['findings']).filter(isObject)
  if (findings.length === 0) return `caps: ${files} file(s) checked · 0 findings`
  return [
    `caps: ${files} file(s) checked · ${findings.length} finding(s)`,
    ...findings.map(
      f => `  ${str(f['file'])}:${num(f['line'])}  ${str(f['rule'])} [${str(f['severity'])}] ${str(f['message'])}`,
    ),
  ].join('\n')
}

const USAGE_BAND = 'slash-usage'
const DESCRIPTION_CELLS = 120
const COMMAND_TOKEN = /(?:^|\s)\/([A-Za-z0-9][\w:.-]*)(?=\s|$)/g
const SLASH_TOKEN = /^\/(?:[A-Za-z0-9][\w:.-]*)?$/
const SUGGEST_LIMIT = 8

// The last `/name` token, at the start or after whitespace, that begins before the caret; '' when none does.
export const commandOf = (text: string, cursor: number = text.length): string => {
  let name = ''
  for (const m of text.matchAll(COMMAND_TOKEN)) {
    if ((m.index ?? 0) + m[0].indexOf('/') >= cursor) break
    name = m[1] ?? ''
  }
  return name
}

// Commands whose name starts with the prefix, then those containing it, by name, at most SUGGEST_LIMIT.
export const slashMatches = (commands: readonly CommandUsage[], prefix: string): readonly CommandUsage[] => {
  const want = prefix.toLowerCase()
  const byName = [...commands].sort((a, b) => a.name.localeCompare(b.name))
  const heads = byName.filter(c => c.name.toLowerCase().startsWith(want))
  const inner = byName.filter(c => !c.name.toLowerCase().startsWith(want) && c.name.toLowerCase().includes(want))
  return [...heads, ...inner].slice(0, SUGGEST_LIMIT)
}

// Typeahead rows for a `/name` token typed after other text; a token at the start is left to the engine's menu.
export const slashSuggestions = async (host: Host, t: PromptToken): Promise<readonly PromptSuggestion[]> => {
  if (t.start === 0 || !SLASH_TOKEN.test(t.token)) return []
  const matches = slashMatches(await host.commands.list(), t.token.slice(1))
  return matches.map(c => ({
    text: `/${c.name} `,
    label: c.argumentHint === undefined ? `/${c.name}` : `/${c.name} ${c.argumentHint}`,
    description: c.description,
  }))
}

// The hint line, then the description's first line clipped so the band stays one row per line.
export const usageLines = (usage: CommandUsage): readonly string[] => {
  const head = `/${usage.name} ${usage.argumentHint ?? '(no arguments declared)'}`
  const about = usage.description.trim().split('\n')[0] ?? ''
  const clipped = about.length > DESCRIPTION_CELLS ? `${about.slice(0, DESCRIPTION_CELLS - 1)}…` : about
  return clipped === '' ? [head] : [head, `  ${clipped}`]
}

// Redraws when the active command before the caret changes; a lookup overtaken by a later edit is dropped.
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
  const watch = host.prompt.watch(change => void show(commandOf(change.text, change.cursor)))
  const suggest = host.prompt.suggest(t => slashSuggestions(host, t))
  return {
    dispose() {
      watch.dispose()
      suggest.dispose()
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
  const dbx = host.commands.register(
    {
      name: 'dbx',
      description: 'Databricks workspace auth and endpoint health table',
      argumentHint: '[--profile <p>] [--refresh] [--discover]',
    },
    async args => {
      const parsed = parseDbxArgs(args)
      if ('error' in parsed) return { text: `dbx: ${parsed.error}` }
      const doc = await runDocument(host, parsed.argv, DBX_SCHEMAS, { allowNonZeroExit: true, timeoutMs: 60_000 })
      return { text: doc.ok ? renderDbxCheck(doc.value) : `dbx: ${doc.error}` }
    },
  )
  const caps = host.commands.register(
    {
      name: 'caps',
      description: 'Static Go cap, nesting, comment, and Markdown lint check',
      argumentHint: '[--base <ref>] [<path>...]',
    },
    async args => {
      const parsed = parseCapsArgs(args)
      if ('error' in parsed) return { text: `caps: ${parsed.error}` }
      const doc = await runDocument(host, parsed.argv, CAPS_SCHEMAS)
      return { text: doc.ok ? renderCaps(doc.value) : `caps: ${doc.error}` }
    },
  )
  const dimmer = host.ui.dimToolOutputs(isDimmedBashCall)
  return disposeAll([command, dbx, caps, dimmer, usagePanel(host)])
}

export default slashUsage
