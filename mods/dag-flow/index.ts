// dag-flow: shows in-flight barrier-free DAG calls (`run_goroutines`, `ctx_batch`) as a band above the prompt, and
// registers `/dag` (status) and `/ultra-rotate` (next Antigravity Ultra / Databricks / Gemini rotation pick).
// Always on: nothing here reads CODEMODE. Watching a call never changes or refuses it.
//
// `/ultra-rotate` reads `claude-code gateway ultra-rotate --format json` (schema 1): `{schema, tier, bucket, agent,
// provider, profile, pool, model, agy_slug, dispatch_flags: [...], quota: {gemini_remaining, claude_3p_remaining},
// candidates}`. Quota values are fractions 0..1. Unknown fields are ignored.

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
  type Mod,
  type SubmitRewrite,
} from '../shared/host'

const DAG_BAND = 'dag-flow'
const OPS_BAND = 'ops-flow'
const ULTRA_SCHEMAS = [1] as const
const OPS_SCHEMAS = [1] as const
const OPS_TIMEOUT_MS = 180_000
const EXPAND_TIMEOUT_MS = 3_000
const MAX_GRAPH_EXPANSIONS = 4
const MAX_EXPANSION_CHARS = 3_000
const KEY_PREVIEW = 4
const TIERS: ReadonlySet<string> = new Set(['frontier', 'deep', 'standard'])
const TOKEN_SAFE = /^[A-Za-z0-9_./:#-]+$/
const SETUP =
  'in-session: run_goroutines (always on) + <dag-execution> prompt hint; ' +
  'multi-agent: claude-code agents dispatch --brief defaults to --mode goroutines'

export type DagCall = { readonly tool: string; readonly count: number; readonly detail: string }

const plural = (n: number, word: string): string => `${n} ${word}${n === 1 ? '' : 's'}`

// The tool name as the model called it may carry an MCP prefix (`mcp__harness__run_goroutines`).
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

export const describeCall = (name: string, input: unknown): DagCall | null => {
  const tool = toolOf(name)
  if (tool === null) return null
  const body = isObject(input) ? input : {}
  if (tool === 'ctx_batch') return { tool, count: arr(body['commands']).length, detail: '' }
  const tasks = arr(body['tasks'])
  const policy = str(body['policy'], 'all') || 'all'
  return { tool, count: tasks.length, detail: `barrier-free, ${policy}${tasks.length > 0 ? `): ${keysOf(tasks)}` : ')'}` }
}

const summaryLine = (call: DagCall): string =>
  call.tool === 'ctx_batch'
    ? `dag · ctx_batch: ${plural(call.count, 'command')} running concurrently`
    : `dag · run_goroutines: ${plural(call.count, 'task')} running concurrently (${call.detail}`

const statusText = (active: ReadonlyMap<string, DagCall>): string => {
  const live = active.size === 0 ? 'no DAG calls in flight' : [...active.values()].map(summaryLine).join('\n')
  return `${live}\n${SETUP}`
}

const dagTracker = (host: Host): Disposable & { status(): string } => {
  const active = new Map<string, DagCall>()
  const paint = (): void => {
    const lines = [...active.values()].map(summaryLine)
    host.ui.setBand(DAG_BAND, lines.length > 0 ? lines : null, 'prompt')
  }
  const watcher: CallWatcher = call => {
    const info = describeCall(call.name, call.input)
    if (info === null) return
    active.set(call.id, info)
    paint()
    return () => {
      active.delete(call.id)
      paint()
    }
  }
  const watch = host.tools.watch(watcher)
  return {
    status: () => statusText(active),
    dispose() {
      watch.dispose()
      active.clear()
      host.ui.setBand(DAG_BAND, null, 'prompt')
    },
  }
}

// Whitelist parse: each token maps to a fixed `claude-code gateway ultra-rotate` flag, so no user text reaches argv
// except a tier name from TIERS.
export const parseRotateArgs = (args: string): { readonly flags: readonly string[] } | { readonly error: string } => {
  const tokens = args.trim() === '' ? [] : args.trim().split(/\s+/)
  const flags: string[] = []
  for (let i = 0; i < tokens.length; i++) {
    const token = tokens[i] ?? ''
    if (token === '--peek') flags.push('--peek')
    else if (token === '--no-databricks') flags.push('--include-databricks=false')
    else if (token === '--no-offset-gemini') flags.push('--offset-gemini=false')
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
    const slug = rest.find(t => !t.startsWith('-')) ?? ''
    if (slug === '' || !TOKEN_SAFE.test(slug)) return { error: 'usage: /lane new <slug> [--reuse]' }
    return {
      action: 'create',
      argv: ['worktree', 'create', ...(reuse ? ['--reuse'] : []), slug, '--format', 'json'],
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
  return { error: 'usage: /lane [status | new <slug> [--reuse] | gate [<slug>] | land [<slug>] [--clean] | sweep [--dry-run]]' }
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
    return `${verb} lane ${str(doc['name'], '?')}  path=${str(doc['path'])}  branch=${str(doc['branch'])}`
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

const graphSubmitRewriter = (host: Host): SubmitRewrite => async text => {
  const tokens = findGraphTokens(text)
  if (tokens.length === 0) return undefined
  const bin = await cliBinary(host)
  const blocks = await Promise.all(
    tokens.map(async tok => {
      const argv =
        tok.kind === 'slice'
          ? [bin, 'graph', 'slice', '--no-callers', '--max-lines', '80', tok.target]
          : [bin, 'graph', 'impact', tok.target]
      const ran = await host.process.run(argv, { timeoutMs: EXPAND_TIMEOUT_MS }).catch(() => null)
      if (ran === null || ran.exitCode !== 0) return null
      const body = ran.stdout.trim()
      if (body === '' || body === 'none') return null
      const clipped = body.length > MAX_EXPANSION_CHARS ? `${body.slice(0, MAX_EXPANSION_CHARS)}\n…[truncated]` : body
      return `### @${tok.kind}:${tok.target}\n${clipped}`
    }),
  )
  const kept = blocks.filter((b): b is string => b !== null)
  if (kept.length === 0) return undefined
  host.ui.notify(`expanded ${kept.length} codegraph token(s)`)
  return `${text}\n\n<codegraph-context>\n${kept.join('\n\n')}\n</codegraph-context>`
}

const dagFlow: Mod = host => {
  const tracker = dagTracker(host)
  const dag = host.commands.register(
    { name: 'dag', description: 'In-flight DAG calls and the barrier-free setup' },
    async () => ({ text: tracker.status() }),
  )
  const rotate = host.commands.register(
    {
      name: 'ultra-rotate',
      description: 'Next Ultra Claude 3p / Databricks / Gemini rotation pick',
      argumentHint: '[--peek] [--tier frontier|deep|standard] [--no-databricks]',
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
      name: 'verify',
      description: 'Run touched-scope gofmt, build, vet, graph, caps, markdown, and mods checks concurrently',
      argumentHint: '[--all] [--test] [--base <ref>] [<path>...]',
    },
    async args => {
      const parsed = parseVerifyArgs(args)
      if ('error' in parsed) return { text: `verify: ${parsed.error}` }
      const doc = await withOpsBand(host, 'verify · running parallel readiness gate…', () =>
        runDocument(host, ['review', 'verify', ...parsed.flags, '--format', 'json'], OPS_SCHEMAS, {
          allowNonZeroExit: true,
          timeoutMs: OPS_TIMEOUT_MS,
        }),
      )
      return { text: doc.ok ? renderVerify(doc.value) : `verify: ${doc.error}` }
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
  const expand = host.prompt.onSubmit(graphSubmitRewriter(host))
  return disposeAll([tracker, dag, rotate, verify, fleet, laneCmd, expand])
}

export default dagFlow
