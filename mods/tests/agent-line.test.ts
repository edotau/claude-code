// Every case the agent line and collapsed tool rows can show, drawn by the engine and printed by `make test`.
import { describe, expect, mock, test, type TestBody } from 'claude-code/testing'

type Engine = Parameters<TestBody>
type Agent = {
  readonly id: string
  readonly type: string
  readonly description: string
  readonly label?: string
  readonly tokenCount?: number
  readonly status?: 'running' | 'completed'
}
type Case = {
  readonly agents?: readonly Agent[]
  readonly records?: readonly Record<string, unknown>[]
  readonly treeFails?: boolean
  readonly mode?: string
  readonly columns?: number
  readonly bg?: readonly { readonly id: string; readonly description: string; readonly agentId?: string }[]
  readonly finished?: readonly string[]
  readonly press?: string
}

const SESSION = 'sess-gallery'
const NOW = Date.parse('2026-12-15T05:00:00Z')
const iso = (secondsAgo: number): string => new Date(NOW - secondsAgo * 1000).toISOString()

// record is one dispatch as `agents dashboard --tree` prints it, owned by this session unless said otherwise.
const record = (id: string, over: Record<string, unknown> = {}): Record<string, unknown> => ({
  dispatch: {
    id,
    status: 'running',
    owner: SESSION,
    description: 'Goal: the rewrite hook raises',
    time: iso(185),
    route: { agent: 'opencode', provider: 'databricks', served: 'databricks-claude-sonnet-5-5' },
    ...over,
  },
})

const agentState = (a: Agent) => ({
  id: a.id,
  type: a.type,
  name: a.type,
  description: a.description,
  status: a.status ?? ('running' as const),
  kind: 'local_agent' as const,
  taskStatus: 'running' as const,
  label: a.label ?? a.description,
  startTime: NOW - 203_000,
  cwd: '/tmp',
  tokenCount: a.tokenCount ?? 0,
  tokenSamples: [] as number[],
  hasRow: true,
})

const say = (title: string, lines: readonly string[]): void => {
  const out = (globalThis as unknown as { console: { log(text: string): void } }).console
  out.log(['--- agent line case ---', `# ${title}`, ...(lines.length > 0 ? lines : ['(nothing drawn)']), '--- end case ---'].join('\n'))
}

const texts = async (view: { findAll(q: { type: string }): Promise<readonly { readonly text: string }[]> }): Promise<string[]> => {
  const all = [...(await view.findAll({ type: 'Text' })), ...(await view.findAll({ type: 'Button' }))]
  return all.map(t => t.text).filter(t => t.trim() !== '')
}

// draw runs one case through the engine and returns the lines it put on the agent line, rows first then the band.
const draw = async ($: Engine[0], on: Engine[1], c: Case): Promise<string[]> => {
  const clock = mock.clock(on)
  mock.env(on, { CLAUDE_CODE_PLUGIN_DIRS: '/tmp/cfg/mods', ...(c.mode !== undefined ? { CLAUDE_CODE_AGENT_ROW_MODE: c.mode } : {}) })
  mock.store(on)
  const agents = (c.agents ?? []).map(agentState)
  on('session.start', async (_$, e) => ({ cwd: e.cwd }))
  on('session.end', async () => ({ sessionId: SESSION }))
  on('command.register', async (_$, e) => ({ value: { command: e.name } }))
  on('tool.register', async (_$, e) => ({ value: { tool: e.name } }))
  on('session.id', async () => ({ value: SESSION }))
  on('session.model', async () => ({ value: 'databricks-claude-opus-5-5' }))
  on('session.machine', async () => ({
    value: { sysname: 'Darwin', release: '24.0.0', machine: 'arm64', packageManagers: [], runtimes: ['node'] },
  }))
  on('session.surfaces', async () => ({ value: ['terminal'] }))
  on('agent.list', async () => ({ value: agents }))
  on('process.run', async (_$, e) => {
    const tree = e.argv.includes('dashboard')
    const fail = tree && c.treeFails === true
    const stdout = e.argv.includes('--served-model')
      ? 'databricks-claude-haiku-5-5\n'
      : JSON.stringify({ schema: 1, groups: [{ roots: c.records ?? [] }] })
    return {
      value: {
        exitCode: fail ? 1 : 0,
        stdout: fail ? '' : stdout,
        stderr: fail ? 'proxy: connection refused' : '',
        isStdoutTruncated: false,
        isStderrTruncated: false,
      },
    }
  })
  on('fs.list', async () => ({ value: [] }))
  on('ui.toast', async () => ({ value: undefined }))
  on('tool.call', async (_$, e) =>
    e.tool === 'Bash'
      ? { result: { stdout: '', stderr: '', backgroundTaskId: String((e as { id?: unknown }).id ?? 'bk') }, content: [{ type: 'text', text: 'started' }] }
      : { result: 'ok', content: [{ type: 'text', text: 'ok' }] },
  )

  await $.session.start({ cwd: '/tmp', surface: 'terminal', isInteractive: true })
  for (const a of c.agents ?? []) {
    await $.tool.call({ tool: 'Agent', subagent_type: a.type, description: a.description, prompt: a.description })
  }
  for (const b of c.bg ?? []) {
    await $.tool.call({
      tool: 'Bash',
      id: b.id,
      command: b.description,
      description: b.description,
      run_in_background: true,
      ...(b.agentId !== undefined ? { agentId: b.agentId } : {}),
    })
  }
  await clock.advance(5_000)
  for (const id of c.finished ?? []) {
    await $.session.append({
      origin: { kind: 'task-notification' },
      message: {
        role: 'user',
        content: [{ type: 'text', text: `<task-notification><task-id>${id}</task-id><status>completed</status></task-notification>` }],
      },
    } as never)
  }

  const status = await $.ui.mount({
    plugin: 'harness-mods',
    surface: 'terminal',
    component: 'StatusLine',
    props: { text: '', columns: c.columns ?? 100, maxRows: 1, isWorking: false, isManaged: false },
  } as never)
  void status
  let hint = await $.ui.mount({
    plugin: 'harness-mods',
    surface: 'terminal',
    component: 'PromptHint',
    props: { isDraft: false, isWorking: false, hint: '? for shortcuts' },
  })
  if (c.press !== undefined) {
    await hint.press({ key: `dispatch-row:${c.press}` } as never)
    hint = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'PromptHint',
      props: { isDraft: false, isWorking: false, hint: '? for shortcuts' },
    })
  }
  const rows: string[] = []
  for (const a of agents) {
    const row = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'AgentRow',
      props: { ...a, rowIds: [a.id], isHidden: false },
    } as never)
    rows.push(...(await texts(row)))
  }
  const lines = [...rows, ...(await texts(hint))]
  await $.session.end({ reason: 'other', sessionId: SESSION, resume: { id: SESSION } })
  return lines
}

const ROSTER = ['claude', 'codex', 'copilot', 'gemini', 'opencode', 'Explore', 'Plan']
// typed checks that every agent line names one of the `agents/` roster types and carries no dot separator.
const typed = (lines: readonly string[]): void => {
  const rows = lines.filter(l => /databricks-/.test(l))
  for (const line of rows) {
    expect(ROSTER.some(type => new RegExp(`(^|[○❯├└] )${type}\\s`).test(line))).toBe(true)
    expect(line.includes('·')).toBe(false)
  }
}

describe('agent line gallery', () => {
  test('1 main-session background task: a band row under the session model id', async ($, on) => {
    const lines = await draw($, on, { bg: [{ id: 'bk1', description: 'Run make test' }] })
    say('main-session background task', lines)
    expect(lines.some(l => l.includes('○ claude    databricks-claude-opus-5-5: Run make test'))).toBe(true)
    typed(lines)
  })

  test('2 main-session background task that finished: its row is gone', async ($, on) => {
    const lines = await draw($, on, { bg: [{ id: 'bk1', description: 'Run make test' }], finished: ['bk1'] })
    say('main-session background task, finished', lines)
    expect(lines.some(l => l.includes('Run make test'))).toBe(false)
  })

  test('3 subagent: the served-model line beneath its row', async ($, on) => {
    const lines = await draw($, on, { agents: [{ id: 'ag-1', type: 'Explore', description: 'scan repo', tokenCount: 211_021 }] })
    say('subagent row', lines)
    expect(lines.some(l => l.includes('databricks-claude-haiku-5-5'))).toBe(true)
    typed(lines)
  })

  test('4 subagent with its own background task: a child row under its AgentRow', async ($, on) => {
    const lines = await draw($, on, {
      agents: [{ id: 'ag-1', type: 'Explore', description: 'scan repo' }],
      bg: [{ id: 'bk3', description: 'go vet ./internal/proxy/...', agentId: 'ag-1' }],
    })
    say('subagent with a background task', lines)
    typed(lines)
  })

  test('5 band dispatch row: running, agent type then model id', async ($, on) => {
    const lines = await draw($, on, { records: [record('20261215T045655.000-opencode')] })
    say('band dispatch row, running', lines)
    expect(lines.some(l => l.includes('○ opencode  databricks-claude-sonnet-5-5: Goal: the rewrite hook raises'))).toBe(true)
    typed(lines)
  })

  test('6 band dispatch row with tokens', async ($, on) => {
    const lines = await draw($, on, {
      records: [record('20261215T045655.000-opencode', { usage: { input_tokens: 9_000, output_tokens: 3_300 } })],
    })
    say('band dispatch row with tokens', lines)
    expect(lines.some(l => /↓ 12\.3k\s+\d+m\d{2}s$/.test(l))).toBe(true)
  })

  test('7 band dispatch row while it works: its active tools and time since progress', async ($, on) => {
    const lines = await draw($, on, {
      records: [record('20261215T045605.000-codex', { description: 'busy leaf', evidence: { schema: 1, active_tools: 2, last_progress: iso(5) } })],
    })
    say('band dispatch row while it works', lines)
    expect(lines.some(l => l.includes('busy leaf  active tools: 2  progress'))).toBe(true)
    typed(lines)
  })
  test('8 more dispatch rows than the band shows: a "more" line', async ($, on) => {
    const records = Array.from({ length: 11 }, (_, i) =>
      record(`20261215T0456${String(10 + i)}.000-opencode`, { description: `leaf ${i + 1}`, time: iso(300 - i) }),
    )
    const lines = await draw($, on, { records })
    say('more dispatch rows than fit', lines)
    expect(lines.some(l => /… \d+ more/.test(l))).toBe(true)
  })

  test('9 the dispatch tree cannot be read: one error line', async ($, on) => {
    const lines = await draw($, on, { treeFails: true })
    say('dispatch tree unreadable', lines)
    expect(lines.some(l => l.includes('dispatch: could not read the tree'))).toBe(true)
  })

  test('10 a selected row opens its drawer: agent, model, provider and state', async ($, on) => {
    const id = '20261215T045655.000-opencode'
    const lines = await draw($, on, { records: [record(id)], press: id })
    say('selected row with its drawer open', lines)
    expect(lines.some(l => l.includes('opencode  databricks-claude-sonnet-5-5  databricks'))).toBe(true)
    typed(lines)
  })

  test('11 a narrow terminal clips the row, never the agent type', async ($, on) => {
    const lines = await draw($, on, { records: [record('20261215T045655.000-opencode')], columns: 48 })
    say('narrow terminal (48 columns)', lines)
    expect(lines.some(l => l.startsWith('○ opencode  databricks-claude-'))).toBe(true)
  })

  test('12 legacy row mode: the served-model line under the engine row', async ($, on) => {
    const lines = await draw($, on, { agents: [{ id: 'ag-1', type: 'Explore', description: 'scan repo' }], mode: 'legacy' })
    say('legacy row mode', lines)
    typed(lines)
  })

})

const TASKS = [
  { key: 'glob', script: 'ls mods/**/agents/*.ts' },
  { key: 'read', call: 'harness.graph_slice', args: { targets: ['index.d.ts'] } },
  { key: 'grep', after: ['glob'], slice: { grep: 'AgentRowList' } },
]
const RUN_OUT = [
  'goroutines: status=failed tasks=3 duration_ms=1240',
  '--- [glob] status=passed (12ms) ---',
  '--- [read] status=passed (40ms) ---',
  '--- [grep] status=failed (900ms) ---',
].join('\n')

// drawTool mounts one collapsed harness-mods tool row through the engine and returns its lines.
const drawTool = async ($: Engine[0], on: Engine[1], tool: string, input: unknown, props: Record<string, unknown>): Promise<string[]> => {
  mock.clock(on)
  mock.env(on, { CLAUDE_CODE_PLUGIN_DIRS: '/tmp/cfg/mods' })
  mock.store(on)
  on('session.start', async (_$, e) => ({ cwd: e.cwd }))
  on('command.register', async (_$, e) => ({ value: { command: e.name } }))
  on('tool.register', async (_$, e) => ({ value: { tool: e.name } }))
  on('session.id', async () => ({ value: SESSION }))
  on('session.model', async () => ({ value: 'databricks-claude-opus-5-5' }))
  on('session.surfaces', async () => ({ value: ['terminal'] }))
  on('session.end', async () => ({ sessionId: SESSION }))
  on('ui.toast', async () => ({ value: undefined }))
  on('agent.list', async () => ({ value: [] }))
  on('fs.list', async () => ({ value: [] }))
  on('process.run', async () => ({
    value: { exitCode: 0, stdout: '{}', stderr: '', isStdoutTruncated: false, isStderrTruncated: false },
  }))
  await $.session.start({ cwd: '/tmp', surface: 'terminal', isInteractive: true })
  const view = await $.ui.mount({
    plugin: 'harness-mods',
    surface: 'terminal',
    component: 'ToolUse',
    props: { tool_use_id: 'tu-1', tool, input, isInterrupted: false, isErrored: false, ...props },
  } as never)
  const lines = await texts(view)
  await $.session.end({ reason: 'other', sessionId: SESSION, resume: { id: SESSION } })
  return lines
}

describe('tool row gallery', () => {
  test('run_goroutines while it runs: every task in flight', async ($, on) => {
    const lines = await drawTool($, on, 'mcp__harness-mods__run_goroutines', { description: 'agent row lookups', tasks: TASKS }, { isRunning: true })
    say('run_goroutines, running', lines)
    expect(lines[0]).toBe('⌄ ◐ goroutines    agent row lookups · 3 tasks')
    expect(lines.slice(1)).toEqual(['    ├─ ◐ glob  ls mods/**/agents/*.ts', '    ├─ ◐ read  harness.graph_slice', '    └─ ◐ grep  slice AgentRowList'])
  })

  test('run_goroutines done: each task marked from its result, the duration at the right', async ($, on) => {
    const lines = await drawTool($, on, 'mcp__harness-mods__run_goroutines', { description: 'agent row lookups', tasks: TASKS }, {
      isRunning: false,
      output: [{ type: 'text', text: RUN_OUT }],
    })
    say('run_goroutines, done', lines)
    expect(lines.some(l => l.trim() === '1.2s')).toBe(true)
    expect(lines).toContain('    ├─ ✓ glob  ls mods/**/agents/*.ts')
    expect(lines).toContain('    └─ ✗ grep  slice AgentRowList')
  })

  test('ctx_batch done: each command marked by its exit code', async ($, on) => {
    const lines = await drawTool($, on, 'mcp__harness-mods__ctx_batch', { commands: ['git status', 'false'] }, {
      isRunning: false,
      output: [{ type: 'text', text: '=== Command: git status (exit 0) ===\nok\n=== Command: false (exit 1) ===' }],
    })
    say('ctx_batch, done', lines)
    expect(lines).toEqual(['⌄ ✓ batch         2 commands', '    ├─ ✓ git status', '    └─ ✗ false'])
  })
})
