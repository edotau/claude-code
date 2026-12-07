// The Claude Code binding for the harness mods: it gives each mod the Host of ../shared/host.ts, built on the
// engine interface. A mod knows nothing of the engine; this file is the only one that imports 'claude-code'.

import { atom, read, update } from 'claude-code'
import type { EngineInterface, Register } from 'claude-code'

import dispatchSpawn from '../dispatch-spawn/index'
import type { CommandResult, Disposable, Host, Mod, ProcessResult, RunOptions, StreamHandle } from '../shared/host'
import type { Bands } from '../types'

const bands = atom({ plugin: 'harness-mods', key: 'bands' } as const, {} as Bands)

// The mods this plugin loads. A mod is added here once it has been checked live in a session.
const MODS: readonly Mod[] = [dispatchSpawn]

type Runner = (args: string) => Promise<CommandResult>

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

const unbound = (what: string): never => {
  throw new Error(`harness-mods: ${what} is not bound to Claude Code yet`)
}

const hostOf = ($: EngineInterface, commands: Map<string, Runner>): Host => ({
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
    register: () => unbound('tools.register'),
    intercept: () => unbound('tools.intercept'),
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
  const loaded: Disposable[] = []

  // A headless run (`claude -p`, a dispatched leaf) has no prompt to draw above, so it loads no mod and polls nothing.
  on('session.start', async ($, e, next) => {
    if (!e.isInteractive) return next(e)
    const host = hostOf($, commands)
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
