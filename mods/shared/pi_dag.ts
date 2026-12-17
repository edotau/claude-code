// Goroutines pattern playbook and the Pi extension that keeps it always on.

import type { ExtensionAPI } from './pi'

// Built-in concurrency pattern playbook added to the Pi system prompt.
export const DAG_SESSION_PLAYBOOK =
  'Run steps as goroutines: single agent, with no subagent, through run_goroutines whenever 2+ ' +
  'reads, lookups, codegraph slices, checks, or disjoint-file steps can overlap. Match the task shape instead of ' +
  'sequential single calls:\n' +
  '- Zero-fork inspection: use in-process read, grep, glob, slice, and select (read_only: true) instead of spawning shell commands.\n' +
  '- First-win race: set race_group + first_k: 1 + trigger_rule: "first_success" to fire multiple lookup paths and cancel slower losers.\n' +
  '- 1-turn Map-Reduce: scout items with glob/grep -> fan out via over: "<scout>" ($item / CODEMODE_ITEM) -> reduce via select (flatten, unique, keys).\n' +
  '- Hedge & eager fallback: set hedge_after_ms on slow/network/prompt leaves and trigger_rule: "one_failed_eager" for instant local fallback.\n' +
  '- Quorum consensus: set trigger_rule: "quorum" + quorum: K to unblock downstream once K independent checks pass.\n' +
  '- RW path leases, mutexes & dedupe: declare reads (shared) vs owns (exclusive), named locks for mutual exclusion, and dedupe_key: "auto" for singleflight.\n' +
  '- Pool limits & detach: isolate cpu/io/proc/llm via pool + pool_limits; use detach: true -> await_id to overlap slow builds/tests across turns.\n' +
  '- Subagent, for multi-package edits only: partition with claude-code graph split into disjoint worktree lanes (/lane), workflow run, or agents dispatch --mode goroutines.'

// Concise guidelines attached directly to the run_goroutines tool definition on Pi sessions.
export const PI_GOROUTINES_GUIDELINES: readonly string[] = [
  'Batch 2+ independent reads, searches, slices, or checks in one run_goroutines call using zero-fork read/grep/glob/select/slice.',
  'Use race_group+first_k+first_success for multi-source lookup races, over+select for 1-turn map-reduce, hedge_after_ms+one_failed_eager for slow tasks, quorum for K-of-N checks, reads/owns for RW path leases, dedupe_key:"auto" for singleflight, pool_limits for per-pool caps, and detach/await_id for slow background checks.',
]

// Formatted catalog displayed by /dag patterns in Claude Code and Pi.
export const renderPatternCatalog = (): string =>
  [
    'Goroutines patterns (always on):',
    '  1. Zero-fork inspection     read / grep / glob / slice / select (read_only: true)',
    '  2. First-win race           race_group + first_k: 1 + trigger_rule: "first_success"',
    '  3. 1-turn Map-Reduce        scout (glob/grep) -> over: "<scout>" -> select (flatten, unique)',
    '  4. Hedge/fallback           hedge_after_ms + trigger_rule: "one_failed_eager"',
    '  5. K-of-N quorum            trigger_rule: "quorum" + quorum: K',
    '  6. RW leases & mutexes      reads (shared), owns (exclusive), named locks + dedupe_key: "auto"',
    '  7. Pool limits              pool: cpu|io|proc|llm + pool_limits',
    '  8. Detached runs            detach: true -> await_id (MCP, mods, CLI, and Pi)',
    '  9. Subagent dag flow        claude-code graph split + /lane / workflow run / agents dispatch --mode goroutines',
  ].join('\n')

// Adds the goroutines playbook and the /dag patterns command to a Pi ExtensionAPI.
export const installPiDagFlow = (pi: ExtensionAPI): void => {
  pi.on('before_agent_start', event => {
    if (event.systemPrompt.includes('<goroutines-patterns>')) return undefined
    return { systemPrompt: `${event.systemPrompt}\n\n<goroutines-patterns>\n${DAG_SESSION_PLAYBOOK}\n</goroutines-patterns>` }
  })
  pi.registerCommand('dag', {
    description: 'Show the goroutines patterns',
    handler: (_args, ctx) => ctx.ui.notify(renderPatternCatalog(), 'info'),
  })
}
