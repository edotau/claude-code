// dag-flow: shows in-flight barrier-free DAG calls (`run_goroutines`, `ctx_batch`) as a band above the prompt, and
// registers `/dag` (status) and `/ultra-rotate` (next Antigravity Ultra / Databricks / Gemini rotation pick).
// Always on: nothing here reads CODEMODE. Watching a call never changes or refuses it.
//
// `/ultra-rotate` reads `claude-code gateway ultra-rotate --format json` (schema 1): `{schema, tier, bucket, agent,
// provider, profile, pool, model, agy_slug, dispatch_flags: [...], quota: {gemini_remaining, claude_3p_remaining},
// candidates}`. Quota values are fractions 0..1. Unknown fields are ignored.

import {
  arr,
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
} from '../shared/host'

const DAG_BAND = 'dag-flow'
const ULTRA_SCHEMAS = [1] as const
const KEY_PREVIEW = 4
const TIERS: ReadonlySet<string> = new Set(['frontier', 'deep', 'standard'])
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
  const policy = str(body['policy'], 'fail-fast') || 'fail-fast'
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
  return disposeAll([tracker, dag, rotate])
}

export default dagFlow
