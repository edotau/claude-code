// The Claude Code binding for the harness mods: it gives each mod the Host of ../shared/host.ts, built on the
// engine interface. A mod knows nothing of the engine; this file is the only one that imports 'claude-code'.

import { atom, read, update } from 'claude-code'
import type { EngineInterface, Register } from 'claude-code'

import agentsChat from '../agents-chat/index'
import codemode from '../codemode/index'
import dispatchSpawn from '../dispatch-spawn/index'
import slashUsage from '../slash-usage/index'
import type {
  CommandResult,
  Disposable,
  Host,
  Mod,
  ProcessResult,
  RunOptions,
  StreamHandle,
  ToolCall,
  ToolVerdict,
} from '../shared/host'
import { errorText } from '../shared/host'
import type { Bands } from '../types'

const bands = atom({ plugin: 'harness-mods', key: 'bands' } as const, {} as Bands)

// The mods this plugin loads, in load order.
const MODS: readonly Mod[] = [dispatchSpawn, agentsChat, codemode, slashUsage]

type Runner = (args: string) => Promise<CommandResult>

// What the hooks in `register` consult: runners by command name, tools by the name the engine lists them under
// (the spec's own name kept beside it, which is what a mod's interceptor sees), and the live interceptors.
type Served = { readonly name: string; readonly run: (input: unknown) => Promise<CommandResult> }
type Tools = { readonly served: Map<string, Served>; readonly deciders: Set<(call: ToolCall) => ToolVerdict> }

const childInit = (options: RunOptions): { cwd?: string; env?: Record<string, string> } => ({
  ...(options.cwd !== undefined ? { cwd: options.cwd } : {}),
  ...(options.env !== undefined ? { env: { ...options.env } } : {}),
})

const run = async ($: EngineInterface, argv: readonly string[], options: RunOptions = {}): Promise<ProcessResult> => {
  const ran = await $.process.run(argv, {
    ...childInit(options),
    ...(options.stdin !== undefined ? { stdin: options.stdin } : {}),
    ...(options.timeoutMs !== undefined ? { timeoutMs: options.timeoutMs } : {}),
  })
  return { exitCode: ran.exitCode, stdout: ran.stdout, stderr: ran.stderr }
}

// A long-running child as stdout lines; stderr is kept for `done`, and cancel closes the stream, which ends the child.
const stream = ($: EngineInterface, argv: readonly string[], options: RunOptions = {}): StreamHandle => {
  const child = $.process.spawn({
    argv,
    ...childInit(options),
    ...(options.stdin !== undefined ? { input: options.stdin } : {}),
  })
  let stderr = ''
  let exitCode = 1
  async function* lines(): AsyncGenerator<string> {
    let tail = ''
    for await (const chunk of child) {
      if (chunk.stream === 'stderr') {
        stderr += chunk.text
        continue
      }
      tail += chunk.text
      let at = tail.indexOf('\n')
      while (at >= 0) {
        yield tail.slice(0, at)
        tail = tail.slice(at + 1)
        at = tail.indexOf('\n')
      }
    }
    if (tail !== '') yield tail
  }
  const done = child.result.then(
    end => {
      exitCode = end.code ?? 1
      return { exitCode, stdout: '', stderr }
    },
    () => ({ exitCode, stdout: '', stderr }),
  )
  return {
    lines: lines(),
    done,
    cancel: () => void child.return({ code: null, signal: 'SIGTERM' }),
  }
}

// A tool call's arguments are the event's fields beside the three the engine reserves.
const callOf = (tools: Tools, e: { readonly tool: string }): ToolCall => {
  const { tool, tool_use_id: _id, agentId: _agent, ...input } = e as Record<string, unknown> & { readonly tool: string }
  return { name: tools.served.get(tool)?.name ?? tool, input }
}

const hostOf = ($: EngineInterface, commands: Map<string, Runner>, tools: Tools): Host => ({
  process: {
    run: (argv, options) => run($, argv, options),
    stream: (argv, options) => stream($, argv, options),
  },
  // The engine lists the variables a module reads, so each name is a literal: the mods read this one only.
  env: { get: async name => (name === 'CLAUDE_CODE_BIN' ? $.env.get('CLAUDE_CODE_BIN') : undefined) },
  session: { id: () => $.session.id() },
  commands: {
    register: (spec, runner) => {
      commands.set(spec.name, runner)
      const registered = $.command.register(spec)
      return {
        dispose: () => {
          commands.delete(spec.name)
          void registered.then(r => r.dispose())
        },
      }
    },
  },
  tools: {
    register: (spec, runner) => {
      const registered = $.tool
        .register({ name: spec.name, description: spec.description, inputSchema: { ...spec.inputSchema }, isDeferred: false })
        .then(
          r => {
            tools.served.set(r.tool, { name: spec.name, run: runner })
            return r
          },
          err => {
            $.ui.toast(`harness-mods: tool ${spec.name} was not registered (${errorText(err)})`)
            return null
          },
        )
      return {
        dispose: () =>
          void registered.then(r => {
            if (r === null) return
            tools.served.delete(r.tool)
            return r.dispose()
          }),
      }
    },
    intercept: decide => {
      tools.deciders.add(decide)
      return { dispose: () => void tools.deciders.delete(decide) }
    },
  },
  ui: {
    setBand: (key, lines) =>
      void update($, bands, all => {
        const next: Record<string, readonly string[]> = { ...all }
        if (lines === null) delete next[key]
        else next[key] = lines
        return next
      }),
    notify: text => $.ui.toast(text),
  },
  timers: {
    every: (ms, tick) => {
      const timer = $.clock.every(ms, tick)
      return { dispose: () => timer.cancel() }
    },
  },
})

export const register: Register = on => {
  const commands = new Map<string, Runner>()
  const tools: Tools = { served: new Map(), deciders: new Set() }
  const loaded: Disposable[] = []

  // A headless run (`claude -p`, a dispatched leaf) has no prompt to draw above, so it loads no mod and polls nothing.
  on('session.start', async ($, e, next) => {
    if (!e.isInteractive) return next(e)
    const host = hostOf($, commands, tools)
    for (const mod of MODS) loaded.push(await mod(host))
    return next(e)
  })

  on('session.end', async ($, e, next) => {
    for (const item of loaded.splice(0).reverse()) item.dispose()
    return next(e)
  })

  on('command.run', async ($, e, next) => {
    const runner = commands.get(e.command)
    return runner ? runner(e.args) : next(e)
  })

  // A refusal from a mod's interceptor reaches the model as the tool's error text. A guard that throws is skipped
  // by the engine and the call goes through: a broken check never blocks (R40).
  on('tool.call', async ($, e, next) => {
    const call = callOf(tools, e)
    for (const decide of tools.deciders) {
      const verdict = decide(call)
      if (!verdict.allow) return { deny: verdict.reason }
    }
    return next(e)
  })

  // Serves the tools a mod registered, after the permission check.
  on('tool.run', async ($, e, next) => {
    const served = tools.served.get(e.tool)
    if (!served) return next(e)
    const out = await served.run(callOf(tools, e).input)
    return { result: out.text, content: [{ type: 'text', text: out.text }] }
  })

  on('ui.render', { component: 'AbovePrompt' }, async ($, e, next) => {
    const all = await read($, bands)
    const lines = Object.keys(all)
      .sort()
      .flatMap(key => all[key] ?? [])
    if (e.props.hasSurvey || lines.length === 0) return next(e)
    const { Box, Text } = $.ui.resolve(e)
    return (
      <Box flexDirection="column">
        {lines.map(line => (
          <Text dimColor>{line}</Text>
        ))}
      </Box>
    )
  })
}
