import { describe, expect, test } from 'claude-code/testing'

import { compactBash } from '../codemode/index'
import { rewrittenCall, type Host, type ToolRewrite, type Tools } from '../shared/host'

type Ran = { argv: readonly string[]; stdin: string }

// A Host with only what compactBash reads: the plugin dir env, the session id and one scripted `.hookd` reply.
const fakeHost = (reply: string, pluginDirs = '/cfg/mods'): { host: Host; ran: Ran[] } => {
  const ran: Ran[] = []
  const host = {
    env: { get: async (key: string) => (key === 'CLAUDE_CODE_PLUGIN_DIRS' ? pluginDirs : undefined) },
    session: { id: async () => 'sess-rtk' },
    process: {
      run: async (argv: readonly string[], options?: { stdin?: string }) => {
        ran.push({ argv, stdin: options?.stdin ?? '' })
        return { exitCode: 0, stdout: reply, stderr: '' }
      },
    },
  }
  return { host: host as unknown as Host, ran }
}

const toolsWith = (...rewriters: ToolRewrite[]): Tools => ({ served: new Map(), rewriters: new Set(rewriters) }) as unknown as Tools

describe('codemode rtk rewrite', () => {
  test('asks .hookd --compact-command with the Bash payload and session, and takes its rtk form', async () => {
    const { host, ran } = fakeHost('rtk git status\n')
    const patch = await compactBash(host)({ name: 'Bash', input: { command: 'git status', timeout: 5000 } })
    expect(patch).toEqual({ command: 'rtk git status' })
    expect(ran.length).toBe(1)
    expect(ran[0]?.argv).toEqual(['/cfg/bin/.hookd', '--compact-command'])
    expect(JSON.parse(ran[0]?.stdin ?? '{}')).toEqual({
      hook_event_name: 'PreToolUse',
      tool_name: 'Bash',
      tool_input: { command: 'git status', timeout: 5000 },
      session_id: 'sess-rtk',
    })
  })

  test('leaves the call as written when .hookd prints nothing or the same command', async () => {
    for (const reply of ['', '\n', 'go test ./...\n']) {
      const { host } = fakeHost(reply)
      expect(await compactBash(host)({ name: 'Bash', input: { command: 'go test ./...' } })).toBeUndefined()
    }
  })

  test('never runs .hookd for other tools, a missing command or an unknown plugin dir', async () => {
    const calls: { name: string; input: unknown }[] = [
      { name: 'Read', input: { command: 'git status' } },
      { name: 'Bash', input: { description: 'no command' } },
      { name: 'Bash', input: 'git status' },
    ]
    for (const call of calls) {
      const { host, ran } = fakeHost('rtk git status\n')
      expect(await compactBash(host)(call)).toBeUndefined()
      expect(ran.length).toBe(0)
    }
    const { host, ran } = fakeHost('rtk git status\n', '')
    expect(await compactBash(host)({ name: 'Bash', input: { command: 'git status' } })).toBeUndefined()
    expect(ran.length).toBe(0)
  })
})

describe('tool.call rewrite applier', () => {
  test('applies each rewriter in turn and keeps the call envelope', async () => {
    const first: ToolRewrite = async () => ({ command: 'rtk git status' })
    const second: ToolRewrite = async call => ({ seen: (call.input as { command: string }).command })
    const out = await rewrittenCall(toolsWith(first, second), { tool: 'Bash', tool_use_id: 'u1', command: 'git status' })
    expect(out).toEqual({ tool: 'Bash', tool_use_id: 'u1', command: 'rtk git status', seen: 'rtk git status' })
  })

  test('skips a rewriter that throws or names a reserved key, so the call still runs', async () => {
    const throws: ToolRewrite = async () => {
      throw new Error('hookd gone')
    }
    const reserved: ToolRewrite[] = [
      async () => ({ tool: 'Read' }),
      async () => ({ tool_use_id: 'other' }),
      async () => ({ agentId: 'a2' }),
    ]
    const sent = { tool: 'Bash', tool_use_id: 'u1', command: 'git status' }
    expect(await rewrittenCall(toolsWith(throws, ...reserved), sent)).toEqual(sent)
    expect(await rewrittenCall(toolsWith(), sent)).toEqual(sent)
  })
})
