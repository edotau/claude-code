import { describe, expect, mock, test } from 'claude-code/testing'

import {
  agentChildRows,
  eventOf,
  linkClaims,
  mainBgItems,
  modelRows,
  parseSpawn,
  rowsOf,
  type Claim,
} from '../dispatch-spawn/index'
import { bgLine, childLine, formatAgentRowBody, MAIN_LOOP } from '../dispatch-spawn/rows'
import { formatDispatchRow, handleDispatchKey, toggleDispatch, type DispatchView } from '../shared/host'

describe('dispatch-spawn agent_type and served model labels', () => {
  test('Pi stays a runner across the dispatch stream, dashboard and row labels', () => {
    for (const [agentType, agent, runner, expected] of [
      ['', 'gemini', 'pi', 'gemini'],
      ['gemini', 'opencode', 'serve', 'gemini'],
      ['copilot', 'opencode', 'serve', 'copilot'],
      ['opencode', 'opencode', 'serve', 'opencode'],
      ['opencode', 'opencode', 'pi', 'opencode'],
      ['Explore', 'claude', 'pi', 'Explore'],
      ['Plan', 'claude', 'pi', 'Plan'],
      ['pi', 'opencode', 'pi', 'opencode'],
      [' PI ', 'codex', 'pi', 'codex'],
      ['pilot', 'copilot', 'pi', 'pilot'],
      ['', 'Pi', 'pi', ''],
    ] as const) {
      const dispatch = { id: 'd1', agent_type: agentType, route: { agent, runner, served: 'model' } }
      const event = eventOf(JSON.stringify({ schema: 1, type: 'started', dispatch }))
      const [row] = rowsOf({ schema: 1, groups: [{ roots: [{ dispatch }] }] })
      expect(event?.agent).toBe(expected)
      expect(row?.agent).toBe(expected)
      expect(row?.id).toBe('d1')
      expect(row?.model).toBe('model')
    }
    expect(formatAgentRowBody('PI', 'model: task', 0, 0, 0)).toBe(formatAgentRowBody('', 'model: task', 0, 0, 0))
  })

  test('parseSpawn accepts --agent-type and --role as flags', () => {
    const parsed = parseSpawn('--agent-type Explore --role researcher --pool databricks scan internal/workflow')
    expect(parsed.ok).toBe(true)
    if (!parsed.ok) return
    expect(parsed.value.flags).toEqual([
      '--agent-type',
      'Explore',
      '--role',
      'researcher',
      '--pool',
      'databricks',
    ])
    expect(parsed.value.task).toBe('scan internal/workflow')
  })

  test('eventOf and rowsOf prefer agent_type over route.agent and keep full served model id', () => {
    const ev = eventOf(
      JSON.stringify({
        schema: 1,
        type: 'started',
        dispatch: {
          id: '20261211T050000.000-claude',
          status: 'running',
          agent_type: 'Explore',
          route: {
            agent: 'claude',
            provider: 'databricks',
            model: 'claude-haiku-5-5',
            served: 'databricks-claude-haiku-5-5',
          },
        },
      }),
    )
    expect(ev?.agent).toBe('Explore')
    expect(ev?.model).toBe('databricks-claude-haiku-5-5')

    const rows = rowsOf({
      schema: 1,
      groups: [
        {
          roots: [
            {
              dispatch: {
                id: '20261211T050001.000-claude',
                status: 'running',
                agent_type: 'Plan',
                description: 'audit layers',
                time: '2026-12-11T05:00:01Z',
                route: {
                  agent: 'claude',
                  provider: 'databricks',
                  surface: 'gateway',
                  model: 'claude-opus-5-5',
                },
              },
            },
          ],
        },
      ],
    })
    expect(rows).toHaveLength(1)
    expect(rows[0]?.agent).toBe('Plan')
    expect(rows[0]?.routeAgent).toBe('claude')
    expect(rows[0]?.model).toBe('system.ai.claude-opus-5-5')
  })

  test('linkClaims matches --agent-type Explore against route.agent claude and renders AgentRow children', () => {
    const startedAt = Date.parse('2026-12-11T05:00:05Z')
    const rows = rowsOf({
      schema: 1,
      groups: [
        {
          roots: [
            {
              dispatch: {
                id: '20261211T050005.000-claude',
                status: 'running',
                agent_type: 'Explore',
                description: 'scan repo',
                time: '2026-12-11T05:00:05Z',
                route: {
                  agent: 'claude',
                  provider: 'databricks',
                  served: 'databricks-claude-haiku-5-5',
                },
              },
            },
          ],
        },
      ],
    })
    const claims: Claim[] = [
      { agentId: 'sub-1', at: startedAt - 500, agent: 'explore', text: 'agents dispatch --agent-type explore scan repo' },
    ]
    const linked = linkClaims(rows, claims, new Map())
    expect(linked.bound.get('20261211T050005.000-claude')).toBe('sub-1')

    const child = agentChildRows(rows, linked.bound, new Map(), new Map([['sub-1', 'claude']]), startedAt + 4000)
    expect(child['sub-1']).toEqual([{ text: 'Explore   databricks-claude-haiku-5-5: scan repo', age: '4s' }])
  })

  test('modelRows attaches served model id for Explore and normalized general-purpose/claude agents', () => {
    const served = new Map<string, string>([
      ['explore\u0000scan repo', 'databricks-claude-haiku-5-5'],
      ['general-purpose\u0000fix bug', 'databricks-claude-sonnet-5-5'],
      ['claude\u0000fix bug', 'databricks-claude-sonnet-5-5'],
    ])
    const out = modelRows(served, [
      { id: 'a1', type: 'Explore', name: 'Explore', description: 'scan repo', status: 'running' },
      { id: 'a2', type: 'general-purpose', name: 'general-purpose', description: 'fix bug', status: 'running' },
      { id: 'a3', type: 'claude', name: 'claude', description: 'fix bug', status: 'completed' },
    ])
    expect(out).toEqual({
      a1: ['databricks-claude-haiku-5-5'],
      a2: ['databricks-claude-sonnet-5-5'],
    })
  })
})

describe('agent line: roster type, then `<model>: <task>`, no dot separators', () => {
  const now = Date.parse('2026-12-15T05:00:00Z')
  const started = now - 203_000
  const model = 'databricks-claude-opus-5-5'

  test('every row kind renders as `<type> <model>: <task>` with the age at the right', () => {
    const screen = [
      formatAgentRowBody('Explore', `${model}: Reading dispatch eval.go`, 211_021, started, now),
      childLine({ agent: 'opencode', model, description: 'Reviewing overlap.go diff', startedAt: started }, now).text,
      bgLine({ id: 'bk1', label: 'Run make test', startedAt: started }, 'Explore', now).text,
      formatDispatchRow(mainBgItems(new Map([['bk1', { id: 'bk1', agentId: MAIN_LOOP, label: 'Run make test', startedAt: started }]]), model, now)[0]!, false, 72),
      formatDispatchRow({ id: 'd1', agent: 'opencode', model, provider: 'databricks', task: 'Goal: split the walker', status: 'running', age: '3m23s' }, false, 72),
    ].map(line => line.trimEnd())
    expect(screen).toEqual([
      'Explore   databricks-claude-opus-5-5: Reading dispatch eval.go  211.0k tokens  3m23s',
      'opencode  databricks-claude-opus-5-5: Reviewing overlap.go diff',
      'Explore   Run make test',
      '○ claude    databricks-claude-opus-5-5: Run make test              3m23s',
      '○ opencode  databricks-claude-opus-5-5: Goal: split the walker     3m23s',
    ])
  })

  test('every row starts with its roster type and has no dot separator', () => {
    const row = formatDispatchRow({ id: 'd1', agent: 'opencode', model, provider: '', task: 'fix', status: 'running', age: '1s', tokens: 12_300 }, false, 72)
    expect(row.startsWith('○ opencode')).toBe(true)
    expect(row.includes('·')).toBe(false)
    expect(childLine({ agent: 'codex', model, description: 'scan', startedAt: started }, now).text.startsWith('codex')).toBe(true)
  })

  test('the main session background row leaves the subagent rows unchanged', () => {
    const tasks = new Map([
      ['bk1', { id: 'bk1', agentId: MAIN_LOOP, label: 'Run make test', startedAt: started }],
      ['bk2', { id: 'bk2', agentId: 'sub-1', label: 'go vet', startedAt: started }],
    ])
    expect(mainBgItems(tasks, model, now).map(i => i.id)).toEqual(['bg:bk1'])
    expect(agentChildRows([], new Map(), tasks, new Map([['sub-1', 'Explore']]), now)).toEqual({ 'sub-1': [{ text: 'Explore   go vet', age: '3m23s' }] })
  })
})

describe('agent line as the engine draws it', () => {
  test('a subagent row and a main-session background row each start with their roster type', async ($, on) => {
    const clock = mock.clock(on)
    mock.env(on, { CLAUDE_CODE_PLUGIN_DIRS: '/tmp/cfg/mods' })
    mock.store(on)
    const sub = {
      id: 'ag-7',
      type: 'Explore',
      name: 'Explore',
      description: 'scan repo',
      status: 'running' as const,
      kind: 'local_agent' as const,
      taskStatus: 'running' as const,
      label: 'scan repo',
      startTime: 1_000,
      cwd: '/tmp',
      tokenCount: 211_021,
      tokenSamples: [] as number[],
      hasRow: true,
    }
    on('session.start', async (_$, e) => ({ cwd: e.cwd }))
    on('session.end', async () => ({ sessionId: 'sess-visual' }))
    on('command.register', async (_$, e) => ({ value: { command: e.name } }))
    on('tool.register', async (_$, e) => ({ value: { tool: e.name } }))
    on('session.id', async () => ({ value: 'sess-visual' }))
    on('session.model', async () => ({ value: 'databricks-claude-opus-5-5' }))
    on('session.machine', async () => ({
      value: { sysname: 'Darwin', release: '24.0.0', machine: 'arm64', packageManagers: [], runtimes: ['node'] },
    }))
    on('session.surfaces', async () => ({ value: ['terminal'] }))
    on('agent.list', async () => ({ value: [sub] }))
    on('process.run', async (_$, e) => ({
      value: {
        exitCode: 0,
        stdout: e.argv.includes('--served-model') ? 'databricks-claude-haiku-5-5\n' : JSON.stringify({ schema: 1, groups: [] }),
        stderr: '',
        isStdoutTruncated: false,
        isStderrTruncated: false,
      },
    }))
    on('fs.list', async () => ({ value: [] }))
    on('ui.toast', async () => ({ value: undefined }))
    on('tool.call', async (_$, e) =>
      e.tool === 'Bash'
        ? { result: { stdout: '', stderr: '', backgroundTaskId: 'bk-visual' }, content: [{ type: 'text', text: 'started' }] }
        : { result: 'ok', content: [{ type: 'text', text: 'ok' }] },
    )

    await $.session.start({ cwd: '/tmp', surface: 'terminal', isInteractive: true })
    await $.tool.call({ tool: 'Agent', subagent_type: 'Explore', description: 'scan repo', prompt: 'scan repo' })
    await $.tool.call({ tool: 'Bash', command: 'make test', description: 'Run make test', run_in_background: true })
    await clock.advance(5_000)

    const hint = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'PromptHint',
      props: { isDraft: false, isWorking: false, hint: '? for shortcuts' },
    })
    const band = (await hint.findAll({ type: 'Text' })).map(t => t.text).concat((await hint.findAll({ type: 'Button' })).map(b => b.text))
    const row = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'AgentRow',
      props: { ...sub, rowIds: ['ag-7'], isHidden: false },
    })
    const agent = (await row.findAll({ type: 'Text' })).map(t => t.text)
    const screen = [...agent, ...band].filter(line => line.trim() !== '')

    expect(screen.some(line => line.includes('○ claude    databricks-claude-opus-5-5: Run make test'))).toBe(true)
    expect(screen.some(line => line.includes('databricks-claude-haiku-5-5'))).toBe(true)
    expect(screen.some(line => line.includes('Explore   databricks-claude-haiku-5-5'))).toBe(true)

    await $.session.end({ reason: 'other', sessionId: 'sess-visual', resume: { id: 'sess-visual' } })
  })
})

describe('dispatch-spawn AgentRow rendering', () => {
  test('mouse and Enter toggle only the selected execution, even with duplicate labels', () => {
    const calls: (string | null)[] = []
    const item = { agent: 'gemini', model: 'flash', provider: '', task: 'check', status: 'running', age: '1s' }
    const view: DispatchView = {
      band: {
        rows: ['a', 'b'].map(id => ({ ...item, id })),
        onToggle: id => { calls.push(id) },
        onStop: () => { throw new Error('opening and closing must never cancel') },
      },
      promptEmpty: true, engineHasManage: true, footerColumns: 90, selectedId: null,
    }
    expect(handleDispatchKey(view, { key: 'down' })).toBe(false)
    expect(handleDispatchKey(view, { key: 'down', shift: true })).toBe(true)
    toggleDispatch(view, 'b')
    expect(view.selectedId).toBe('b')
    if (!view.band) throw new Error('missing dispatch band')
    view.band = { ...view.band, expanded: { id: 'b', header: '', task: '', lines: [], canStop: true } }
    expect(handleDispatchKey(view, { key: 'return' })).toBe(true)
    expect(view.selectedId).toBe(null)
    toggleDispatch(view, 'expired')
    expect(calls).toEqual(['b', null])
  })

  test('renders the served model and opens the native transcript by agent id', async ($, on) => {
    const clock = mock.clock(on)
    mock.env(on, { CLAUDE_CODE_PLUGIN_DIRS: '/tmp/cfg/mods' })
    mock.store(on)
    const exploreAgent = {
      id: 'ag-1',
      type: 'Explore',
      name: 'Explore',
      description: 'scan repo',
      status: 'running' as const,
      kind: 'local_agent' as const,
      taskStatus: 'running' as const,
      label: 'scan repo',
      startTime: 1_000,
      cwd: '/tmp',
      tokenCount: 0,
      tokenSamples: [] as number[],
      hasRow: true,
    }
    on('session.start', async (_$, e) => ({ cwd: e.cwd }))
    on('session.end', async () => ({ sessionId: 'sess-agentrow' }))
    on('command.register', async (_$, e) => ({ value: { command: e.name } }))
    on('tool.register', async (_$, e) => ({ value: { tool: e.name } }))
    on('session.id', async () => ({ value: 'sess-agentrow' }))
    on('session.machine', async () => ({
      value: { sysname: 'Darwin', release: '24.0.0', machine: 'arm64', packageManagers: [], runtimes: ['node'] },
    }))
    on('session.surfaces', async () => ({ value: ['terminal'] }))
    const opened: string[] = []
    on('ui.view', async (_$, e) => {
      opened.push(e.agentId ?? '')
      return { value: {} }
    })
    on('agent.list', async () => ({ value: [exploreAgent, { ...exploreAgent, id: 'ag-2' }] }))
    on('process.run', async (_$, e) => {
      if (e.argv.includes('--served-model')) {
        return {
          value: {
            exitCode: 0,
            stdout: 'databricks-claude-haiku-5-5\n',
            stderr: '',
            isStdoutTruncated: false,
            isStderrTruncated: false,
          },
        }
      }
      return {
        value: {
          exitCode: 0,
          stdout: JSON.stringify({ schema: 1, groups: [] }),
          stderr: '',
          isStdoutTruncated: false,
          isStderrTruncated: false,
        },
      }
    })
    on('fs.list', async () => ({ value: [] }))
    on('ui.toast', async () => ({ value: undefined }))
    on('tool.call', async () => ({ result: 'ok', content: [{ type: 'text', text: 'ok' }] }))

    await $.session.start({ cwd: '/tmp', surface: 'terminal', isInteractive: true })

    await $.tool.call({
      tool: 'Agent',
      subagent_type: 'Explore',
      description: 'scan repo',
      prompt: 'scan repo',
    })
    await clock.advance(5_000)

    const row = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'AgentRow',
      props: { ...exploreAgent, rowIds: ['ag-1'], isHidden: false },
    })
    expect(await row.keepsBeneath()).toBe(true)
    const texts = (await row.findAll({ type: 'Text' })).map(t => t.text)
    expect(texts.some(t => t.includes('databricks-claude-haiku-5-5'))).toBe(true)

    const result = (agentId: string, columns = 110, isExpanded = false) => $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'ToolResult',
      viewport: { columns, rows: 32, isFullscreen: true },
      props: {
        tool: 'Agent', tool_use_id: `launch-${agentId}`, isErrored: false, isExpanded,
        output: { status: 'async_launched', agentId },
      },
    })
    const launch = await result('ag-2')
    expect(await launch.keepsBeneath()).toBe(true)
    await launch.press({ key: 'agent-view:ag-2' })
    expect(opened).toEqual(['ag-2'])
    for (const site of [await result('external'), await result('ag-1', 48), await result('ag-1', 110, true)]) {
      expect(await site.keepsBeneath()).toBe(true)
      expect(await site.findAll({ type: 'Button' })).toHaveLength(0)
    }

    await $.session.end({ reason: 'other', sessionId: 'sess-agentrow', resume: { id: 'sess-agentrow' } })
  })
})
