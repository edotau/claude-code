// Session-wide DAG and goroutine concurrency pattern playbook and Pi extension for always-on DAG execution.

import type { ExtensionAPI, PiToolCallVerdict } from './pi'

// Prefix-cached context block name injected once per session via prompt.context.
export const DAG_CONTEXT_BLOCK_NAME = 'dagConcurrencyPatterns'

// Compact 2-line playbook for lean models and teammate loops where prompt budget is tight.
export const DAG_COMPACT_PLAYBOOK =
  'Batch 2+ independent reads, searches, codegraph slices, or checks in one run_goroutines call (zero-fork read/grep/glob/slice/select; zero subagent overhead).\n' +
  'Use race_group+first_k for multi-source races, over+select for map-reduce, reads/owns for safe concurrent edits, and detach/await_id for slow checks.'

// Built-in concurrency pattern playbook loaded selectively via prompt.compose (Claude Code) and Pi system prompt.
export const DAG_SESSION_PLAYBOOK =
  'Within 1 thread (main conversation, zero subagent overhead), default to barrier-free Go goroutine DAG execution via ' +
  'run_goroutines (mcp__harness-mods__run_goroutines in Claude Code; run_goroutines on Pi / harness MCP) whenever 2+ ' +
  'reads, lookups, codegraph slices, checks, or disjoint-file steps can overlap. Match the task shape instead of ' +
  'sequential single calls:\n' +
  '- Zero-fork inspection: use in-process read, grep, glob, slice, and select (read_only: true) instead of spawning shell commands.\n' +
  '- First-win race: set race_group + first_k: 1 + trigger_rule: "first_success" to fire multiple lookup paths and cancel slower losers.\n' +
  '- 1-turn Map-Reduce: scout items with glob/grep -> fan out via over: "<scout>" ($item / CODEMODE_ITEM) -> reduce via select (flatten, unique, keys).\n' +
  '- Tail-cut hedge & eager fallback: set hedge_after_ms on slow/network/prompt leaves and trigger_rule: "one_failed_eager" for instant local fallback.\n' +
  '- Quorum consensus: set trigger_rule: "quorum" + quorum: K to unblock downstream once K independent checks pass.\n' +
  '- RW path leases & dedupe: declare reads (shared) vs owns (exclusive) for safe reader/writer concurrency and dedupe_key: "auto" for singleflight.\n' +
  '- Bulkheads & turn-overlap futures: isolate cpu/io/proc/llm via pool + pool_limits; use detach: true -> await_id to overlap slow builds/tests across turns.\n' +
  '- Multi-package edits (escalate only when needed): partition with claude-code graph split into disjoint worktree lanes (/lane), workflow run, or agents dispatch --mode goroutines.'

// Concise guidelines attached directly to the run_goroutines tool definition on Pi sessions.
export const PI_GOROUTINES_GUIDELINES: readonly string[] = [
  'Batch 2+ independent reads, searches, slices, or checks in one run_goroutines call using zero-fork read/grep/glob/select/slice.',
  'Use race_group+first_k+first_success for multi-source lookup races, over+select for 1-turn map-reduce, hedge_after_ms+one_failed_eager for tail-cutting, quorum for K-of-N checks, reads/owns for RW path leases, dedupe_key:"auto" for singleflight, pool_limits for bulkheads, and detach/await_id for slow background checks.',
]

type PatternRule = {
  readonly id: string
  readonly match: RegExp
  readonly recipe: string
}

const PATTERN_RULES: readonly PatternRule[] = [
  {
    id: 'map-reduce',
    match: /\b(across|every|all files|all packages|sweep|audit|inventory|scan|list all|each package)\b/i,
    recipe: '1-turn Map-Reduce: glob/grep scout -> over: "<scout>" + read/grep -> select (flatten, unique)',
  },
  {
    id: 'race',
    match: /\b(find|locate|where|debug|diagnose|root cause|trace|search|lookup|why)\b/i,
    recipe: 'First-win Race: race_group + first_k: 1 + trigger_rule: "first_success" + dedupe_key: "auto"',
  },
  {
    id: 'rw-leases',
    match: /\b(refactor|implement|edit|update|fix|migrate|rename|wire|add)\b/i,
    recipe: 'RW Path Leases: reads (shared) vs owns (exclusive) in run_goroutines, or graph split for multi-package lanes',
  },
  {
    id: 'hedge-fallback',
    match: /\b(flaky|timeout|latency|slow|api|network|remote|proxy|upstream|fallback|retry)\b/i,
    recipe: 'Tail-cut Hedge & Fallback: hedge_after_ms + trigger_rule: "one_failed_eager" + pool_limits bulkheads',
  },
  {
    id: 'quorum',
    match: /\b(compare|verify|validate|review|evaluate|consensus|benchmark|check)\b/i,
    recipe: 'Quorum & Futures: trigger_rule: "quorum" (K-of-N checks) and detach: true -> await_id for slow builds/tests',
  },
]

// Matches a user prompt to the 1-3 highest-fit goroutine concurrency pattern recipes.
export const matchPromptPatterns = (prompt: string): readonly string[] => {
  const hits: string[] = []
  for (const rule of PATTERN_RULES) {
    if (rule.match.test(prompt)) {
      hits.push(rule.recipe)
      if (hits.length >= 3) break
    }
  }
  return hits
}

// Formatted catalog displayed by /dag patterns in Claude Code and Pi.
export const renderPatternCatalog = (): string =>
  [
    'Built-in run_goroutines & DAG concurrency patterns (always on):',
    '  1. Zero-fork inspection     read / grep / glob / slice / select (read_only: true)',
    '  2. First-win race           race_group + first_k: 1 + trigger_rule: "first_success"',
    '  3. 1-turn Map-Reduce        scout (glob/grep) -> over: "<scout>" -> select (flatten, unique)',
    '  4. Tail-cut hedge/fallback  hedge_after_ms + trigger_rule: "one_failed_eager"',
    '  5. K-of-N quorum            trigger_rule: "quorum" + quorum: K',
    '  6. RW leases & dedupe       reads (shared) vs owns (exclusive) + dedupe_key: "auto"',
    '  7. Resource bulkheads       pool: cpu|io|proc|llm + pool_limits',
    '  8. Turn-overlap futures     detach: true -> await_id',
    '  9. Multi-package lanes      claude-code graph split + /lane / workflow run / agents dispatch --mode goroutines',
  ].join('\n')

const PI_LOOKUP_TOOLS: ReadonlySet<string> = new Set(['read', 'grep', 'find', 'glob'])
const PI_DAG_TOOLS: ReadonlySet<string> = new Set(['run_goroutines', 'ctx_batch', 'run_script'])
const EXPLICIT_DAG_TERMS: readonly string[] = ['run_goroutines', 'goroutines', 'in parallel', 'concurrently', 'fan out', 'fan-out']
const CLAUSE_CONNECTORS: readonly string[] = [' and ', ' also ', ' then ', ' plus ', '; ']
const ACTION_VERB_RE = /\b(?:check|inspect|verify|read|search|find|trace|compare|update|fix|install|test|build|validate|review|optimize|simplify|ensure)\b/g

// Reports whether a lowercased prompt explicitly asks for goroutines, parallel, or DAG execution.
export const hasExplicitDagIntent = (lower: string): boolean => {
  for (let i = 0; i < EXPLICIT_DAG_TERMS.length; i++) {
    const term = EXPLICIT_DAG_TERMS[i] ?? ''
    if (term !== '' && lower.includes(term)) return true
  }
  return /\bdag\b/.test(lower)
}

// Scores compound 1-thread prose prompts that combine multiple action verbs across clause connectors.
export const scoreActionClauses = (lower: string): number => {
  let connHits = 0
  for (let i = 0; i < CLAUSE_CONNECTORS.length; i++) {
    const conn = CLAUSE_CONNECTORS[i] ?? ''
    if (conn !== '' && lower.includes(conn)) connHits++
  }
  if (connHits === 0) return 0
  const verbs = new Set<string>()
  for (const m of lower.matchAll(ACTION_VERB_RE)) {
    const tok = m[0]
    if (tok !== undefined && tok !== '') verbs.add(tok)
  }
  if (lower.includes('make sure')) verbs.add('make sure')
  if ((connHits >= 1 && verbs.size >= 3) || (connHits >= 2 && verbs.size >= 2)) return 3
  return connHits >= 1 && verbs.size >= 2 ? 2 : 0
}

const isPiHighPrompt = (text: string): 'low' | 'medium' | 'high' => {
  const s = text.trim()
  if (s.length < 32 || s.startsWith('/')) return 'low'
  const lower = s.toLowerCase()
  const hits = matchPromptPatterns(s).length
  const pathHits = (s.match(/(?:internal|cmd|mods|skills|rules|docs)\/[A-Za-z0-9_./*-]+/g) ?? []).length
  const score = hits * 2 + Math.min(3, pathHits) + (hasExplicitDagIntent(lower) ? 1 : 0) + scoreActionClauses(lower)
  return score >= 5 ? 'high' : score >= 3 ? 'medium' : 'low'
}

type PiDagState = {
  mode: 'strict' | 'advisory'
  tier: 'low' | 'medium' | 'high'
  satisfied: boolean
  enforcedOnce: boolean
  seqLookups: number
  matched: readonly string[]
}

const resetTurnState = (st: PiDagState, tier: PiDagState['tier'], matched: readonly string[]): void => {
  st.tier = tier
  st.matched = matched
  st.satisfied = false
  st.enforcedOnce = false
  st.seqLookups = 0
}

const registerPiDagCommand = (pi: ExtensionAPI, st: PiDagState): void => {
  pi.registerCommand('dag', {
    description: 'Show built-in DAG concurrency patterns or toggle strict/advisory enforcement',
    handler: (args, ctx) => {
      const [tok = 'status', next] = args.trim().split(/\s+/)
      if (tok === 'patterns') {
        ctx.ui.notify(renderPatternCatalog(), 'info')
        return
      }
      if (tok === 'mode') {
        if (next === 'strict' || next === 'advisory') st.mode = next
        ctx.ui.notify(`dag enforcement mode: ${st.mode}`, 'info')
        return
      }
      ctx.ui.notify(`dag-flow [mode=${st.mode}, turn=${st.tier}, satisfied=${st.satisfied}] · /dag patterns for catalog`, 'info')
    },
  })
}

// Installs the session-wide DAG concurrency pattern playbook and sequential-lookup guard on a Pi ExtensionAPI.
export const installPiDagFlow = (pi: ExtensionAPI): void => {
  const st: PiDagState = { mode: 'strict', tier: 'low', satisfied: false, enforcedOnce: false, seqLookups: 0, matched: [] }

  pi.on('session_start', () => resetTurnState(st, 'low', []))
  pi.on('input', event => {
    const text = event.text ?? ''
    resetTurnState(st, isPiHighPrompt(text), matchPromptPatterns(text))
  })
  pi.on('before_agent_start', event => {
    if (event.systemPrompt.includes('<dag-concurrency-patterns>')) return undefined
    return { systemPrompt: `${event.systemPrompt}\n\n<dag-concurrency-patterns>\n${DAG_SESSION_PLAYBOOK}\n</dag-concurrency-patterns>` }
  })
  pi.on('tool_call', (event): PiToolCallVerdict | undefined => {
    if (PI_DAG_TOOLS.has(event.toolName)) {
      st.satisfied = true
      return undefined
    }
    if (st.mode !== 'strict' || st.satisfied || st.enforcedOnce) return undefined
    if (!PI_LOOKUP_TOOLS.has(event.toolName)) return undefined
    if (++st.seqLookups < (st.tier === 'high' ? 3 : 4)) return undefined
    st.enforcedOnce = true
    const hint = st.matched.length > 0 ? ` Suggested: ${st.matched[0]}.` : ''
    return {
      block: true,
      reason: `dag-flow (strict): 1-thread main turn made ${st.seqLookups} sequential ${event.toolName} calls — batch remaining independent reads/lookups in run_goroutines (read_only: true, zero subagent overhead).${hint}`,
    }
  })
  registerPiDagCommand(pi, st)
}
