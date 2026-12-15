// Pattern label helpers and session-wide concurrency pattern re-exports for dag-flow.

import { arr, isObject, str } from '../shared/host'

export {
  DAG_COMPACT_PLAYBOOK,
  DAG_CONTEXT_BLOCK_NAME,
  DAG_SESSION_PLAYBOOK,
  hasExplicitDagIntent,
  installPiDagFlow,
  matchPromptPatterns,
  renderPatternCatalog,
  scoreActionClauses,
} from '../shared/pi_dag'

// Concise single-agent concurrency pattern hint injected into <dag-enforced> prompts.
export const DAG_PATTERN_HINT =
  'Patterns in run_goroutines: zero-fork read/grep/glob/select/slice, race_group+first_k, hedge_after_ms, ' +
  'over+select 1-turn map-reduce, trigger_rule (quorum|first_success|one_failed_eager), reads/owns RW leases, ' +
  'dedupe_key:"auto", pool_limits bulkheads, and detach/await_id futures.'

// Compact action description for zero-fork actions and pattern modifiers on one run_goroutines task.
export const formatPatternAction = (task: Record<string, unknown>): string => {
  if (isObject(task['read'])) return `read ${str(task['read']['path'])}`.trim()
  if (isObject(task['grep'])) return `grep ${str(task['grep']['pattern'])}`.trim()
  if (isObject(task['glob'])) return `glob ${str(task['glob']['pattern'])}`.trim()
  if (isObject(task['select'])) {
    const from = str(task['select']['from'])
    return from !== '' ? `select ${from}` : 'select deps'
  }
  const slice = isObject(task['slice']) ? arr(task['slice']['targets']).map(t => str(t)).join(' ') || str(task['slice']['grep']) : ''
  if (slice !== '') return `slice ${slice}`
  return ''
}

// Short tag suffix for race, fan-out, or hedged modifiers when present on a task.
export const formatPatternTag = (task: Record<string, unknown>): string => {
  const tags: string[] = []
  const race = str(task['race_group'])
  if (race !== '') tags.push(`race:${race}`)
  const over = str(task['over'])
  if (over !== '') tags.push(`over:${over}`)
  if (typeof task['hedge_after_ms'] === 'number' && task['hedge_after_ms'] > 0) tags.push(`hedge:${task['hedge_after_ms']}ms`)
  return tags.length > 0 ? ` [${tags.join(' ')}]` : ''
}
