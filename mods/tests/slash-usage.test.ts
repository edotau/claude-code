import { describe, expect, mock, test } from 'claude-code/testing'

import { isHelpBashCall } from '../slash-usage/index'

describe('slash-usage help matcher', () => {
  test('matches single unpiped CLI help invocations and rejects non-help or piped calls', () => {
    const yes = [
      'claude-code --help',
      'rg -h',
      'git help worktree',
      'rtk go help test',
      'FOO=1 command claude-code --help',
      '/usr/bin/env git status --help',
    ]
    for (const command of yes) {
      expect(isHelpBashCall({ name: 'Bash', input: { command } })).toBe(true)
    }

    const no = [
      'ls -lh',
      'du -sh .',
      'df -h',
      'grep -h pattern file.txt',
      'rg --help | rg context',
      'echo ok && rg --help',
      'claude-code doctor',
      'cat help',
    ]
    for (const command of no) {
      expect(isHelpBashCall({ name: 'Bash', input: { command } })).toBe(false)
    }
    expect(isHelpBashCall({ name: 'Read', input: { command: 'rg --help' } })).toBe(false)
  })
})

describe('slash-usage ToolResult dimming', () => {
  test('dims collapsed Bash help output and leaves expanded, errored, and non-help rows native', async ($, on) => {
    mock.clock(on)
    mock.env(on, {})
    mock.store(on)
    on('session.start', async (_$, e) => ({ cwd: e.cwd }))
    on('session.end', async () => ({ sessionId: 'sess-test' }))
    on('command.register', async (_$, e) => ({ value: { command: e.name } }))
    on('tool.register', async (_$, e) => ({ value: { tool: e.name } }))
    on('session.id', async () => ({ value: 'sess-test' }))
    on('session.machine', async () => ({
      value: { sysname: 'Darwin', release: '24.0.0', machine: 'arm64', packageManagers: [], runtimes: ['node'] },
    }))
    on('session.surfaces', async () => ({ value: ['terminal'] }))
    on('agent.list', async () => ({ value: [] }))
    on('process.run', async () => ({
      value: { exitCode: 0, stdout: '{}', stderr: '', isStdoutTruncated: false, isStderrTruncated: false },
    }))
    on('fs.list', async () => ({ value: [] }))
    on('ui.toast', async () => ({ value: undefined }))

    await $.session.start({ cwd: '/tmp', surface: 'terminal', isInteractive: true })

    const helpUse = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'ToolUse',
      props: {
        tool_use_id: 'tu-help',
        tool: 'Bash',
        input: { command: 'claude-code --help' },
        isRunning: false,
        isErrored: false,
        isInterrupted: false,
      },
    })
    expect(await helpUse.keepsBeneath()).toBe(true)

    const helpOutput = { stdout: 'line 1\nline 2\nline 3\nline 4\nline 5\n', stderr: '' }
    const helpRes = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'ToolResult',
      props: {
        tool_use_id: 'tu-help',
        tool: 'Bash',
        output: helpOutput,
        isErrored: false,
      },
    })
    expect(await helpRes.keepsBeneath()).toBe(false)
    const rows = await helpRes.findAll({ type: 'Text' })
    expect(rows).toHaveLength(4)
    expect(rows[0]?.text).toContain('line 1')
    expect(rows[3]?.text).toContain('+2 lines (ctrl+o to expand)')

    // Expanded (ctrl+o) and errored rows fall through to the engine's native ToolResult.
    await helpRes.redraw({
      tool_use_id: 'tu-help',
      tool: 'Bash',
      output: helpOutput,
      isErrored: false,
      isExpanded: true,
    })
    expect(await helpRes.keepsBeneath()).toBe(true)

    await helpRes.redraw({
      tool_use_id: 'tu-help',
      tool: 'Bash',
      output: helpOutput,
      isErrored: true,
    })
    expect(await helpRes.keepsBeneath()).toBe(true)

    // Non-help `-h` commands (e.g. `ls -lh`) never dim.
    const lsUse = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'ToolUse',
      props: {
        tool_use_id: 'tu-ls',
        tool: 'Bash',
        input: { command: 'ls -lh' },
        isRunning: false,
        isErrored: false,
        isInterrupted: false,
      },
    })
    expect(await lsUse.keepsBeneath()).toBe(true)
    const lsRes = await $.ui.mount({
      plugin: 'harness-mods',
      surface: 'terminal',
      component: 'ToolResult',
      props: {
        tool_use_id: 'tu-ls',
        tool: 'Bash',
        output: { stdout: 'total 8\n', stderr: '' },
        isErrored: false,
      },
    })
    expect(await lsRes.keepsBeneath()).toBe(true)

    await $.session.end({ reason: 'other', sessionId: 'sess-test', resume: { id: 'sess-test' } })
  })
})
