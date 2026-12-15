// The agent line as the terminal shows it, drawn by the real row functions, printed at the end of `make test`.

import { mainBgItems } from '../dispatch-spawn/index'
import { bgLine, childLine, formatAgentRowBody, MAIN_LOOP } from '../dispatch-spawn/rows'
import { formatDispatchRow } from '../shared/host'

// agentLineScreen renders one sample of every row kind at cols cells: subagent, its children, main background, band.
export const agentLineScreen = (cols: number): string[] => {
  const now = Date.parse('2026-12-15T05:00:00Z')
  const ago = (s: number): number => now - s * 1000
  const opus = 'databricks-claude-opus-5-5'
  const sonnet = 'databricks-claude-sonnet-5-5'
  const kids = [
    childLine({ model: sonnet, description: 'split walker.go', startedAt: ago(42) }, now),
    bgLine({ id: 'b2', label: 'go vet ./internal/proxy/...', startedAt: ago(9) }, now),
  ]
  const main = mainBgItems(new Map([['b1', { id: 'b1', agentId: MAIN_LOOP, label: 'Run make test', startedAt: ago(75) }]]), opus, now)
  const kid = (i: number): string => {
    const k = kids[i]!
    const age = k.age ?? ''
    return `  ${i === kids.length - 1 ? '└' : '├'} ${k.text}${' '.repeat(Math.max(2, cols - 6 - k.text.length - age.length))}${age}`
  }
  return [
    '● main',
    `○ ${formatAgentRowBody(`${opus}: Reading dispatch eval.go`, 211_021, ago(203), now, cols - 2)}`,
    ...kids.map((_, i) => kid(i)),
    ...main.map(item => formatDispatchRow(item, false, cols)),
    formatDispatchRow(
      { id: 'd1', agent: 'opencode', model: sonnet, provider: 'databricks', task: 'Goal: the rewrite hook raises', status: 'running', age: '3m05s' },
      false,
      cols,
    ),
  ]
}
