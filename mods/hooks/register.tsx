// The Claude Code binding for the harness mods: it gives each mod the Host of ../shared/host.ts, built on the
// engine interface. A mod knows nothing of the engine; this file is the only one that imports 'claude-code'.

import { atom, read, update } from 'claude-code'
import type { EngineInterface, Register } from 'claude-code'

import agentsChat from '../agents-chat/index'
import codemode from '../codemode/index'
import dispatchSpawn from '../dispatch-spawn/index'
import slashUsage from '../slash-usage/index'
import type {
  CallOutput,
  CallWatcher,
  CommandResult,
  Disposable,
  Host,
  MessageLabeller,
  MessageRow,
  Mod,
  ProcessResult,
  RunOptions,
  StreamHandle,
  ToolCall,
  ToolVerdict,
} from '../shared/host'
import { errorText } from '../shared/host'
import type { AgentRows, Bands } from '../types'

const bands = atom({ plugin: 'harness-mods', key: 'bands' } as const, {} as Bands)
const agentRows = atom({ plugin: 'harness-mods', key: 'agentRows' } as const, {} as AgentRows)

// The mods this plugin loads, in load order, each under the name its start failure is reported by.
const MODS: readonly (readonly [string, Mod])[] = [
  ['dispatch-spawn', dispatchSpawn],
  ['agents-chat', agentsChat],
  ['codemode', codemode],
  ['slash-usage', slashUsage],
]

// Ends that leave the process and this plugin running (a new conversation follows), so the mods stay loaded.
const KEEP_ON_END: ReadonlySet<string> = new Set(['clear', 'resume', 'logout'])

type Runner = (args: string) => Promise<CommandResult>

// What the hooks in `register` consult: runners by command name, tools by the name the engine lists them under
// (the spec's own name kept beside it, which is what a mod's interceptor sees), and the live interceptors.
type Served = { readonly name: string; readonly run: (input: unknown) => Promise<CommandResult> }
type Tools = {
  readonly served: Map<string, Served>
  readonly deciders: Set<(call: ToolCall) => ToolVerdict>
  readonly watchers: Set<CallWatcher>
  readonly taskNotifiers: Set<(taskId: string) => void>
  readonly labellers: Set<MessageLabeller>
}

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

// A long-running child as stdout lines; stderr is kept for `done`. The child is held by token so cancel closes it
// directly: a `return()` on a spawn stream queues behind the pending read and hangs on a quiet child.
const stream = ($: EngineInterface, argv: readonly string[], options: RunOptions = {}): StreamHandle => {
  const opened = $.process.open({ argv, ...childInit(options) })
  let stderr = ''
  let exitCode = 1
  let ended = (): void => undefined
  const finished = new Promise<void>(resolve => (ended = resolve))
  async function* lines(): AsyncGenerator<string> {
    let tail = ''
    try {
      const { token } = await opened
      if (options.stdin !== undefined) await $.process.send({ token, text: options.stdin })
      await $.process.end({ token })
      for (;;) {
        const piece = await $.process.read({ token })
        if ('exit' in piece) {
          exitCode = piece.exit.code ?? 1
          break
        }
        if (!('text' in piece)) continue
        if (piece.stream === 'stderr') {
          stderr += piece.text
          continue
        }
        tail += piece.text
        let at = tail.indexOf('\n')
        while (at >= 0) {
          yield tail.slice(0, at)
          tail = tail.slice(at + 1)
          at = tail.indexOf('\n')
        }
      }
      if (tail !== '') yield tail
    } finally {
      ended()
    }
  }
  return {
    lines: lines(),
    done: finished.then(() => ({ exitCode, stdout: '', stderr })),
    // SIGTERM lets the dispatch write its canceled record; close is the fallback when the signal cannot be sent.
    cancel: () =>
      void opened
        .then(({ token }) =>
          $.process.signal({ token, signal: 'SIGTERM', to: 'child' }).catch(() => $.process.close({ token })),
        )
        .catch(() => undefined),
  }
}

// A tool call's arguments are the event's fields beside the three the engine reserves.
const callOf = (tools: Tools, e: { readonly tool: string }): ToolCall => {
  const { tool, tool_use_id: _id, agentId: _agent, ...input } = e as Record<string, unknown> & { readonly tool: string }
  return { name: tools.served.get(tool)?.name ?? tool, input }
}

// What a finished call printed, for a watcher: Bash's stdout and stderr; any other tool's text, when it has one.
const outputOf = (out: unknown): CallOutput => {
  const o = (out ?? {}) as { readonly result?: unknown; readonly text?: unknown }
  type BashRecord = { readonly stdout?: unknown; readonly stderr?: unknown; readonly backgroundTaskId?: unknown }
  const res = (o.result ?? {}) as BashRecord
  const parts = [res.stdout, res.stderr, o.text].filter((p): p is string => typeof p === 'string' && p !== '')
  const bgId = typeof res.backgroundTaskId === 'string' && res.backgroundTaskId !== '' ? res.backgroundTaskId : undefined
  return bgId !== undefined
    ? { text: parts.join('\n'), background: true, backgroundTaskId: bgId }
    : { text: parts.join('\n'), background: false }
}

const TASK_ID_TAG = /<task-id>([^<\s]+)<\/task-id>/

// Extracts a finished background task id from a task-notification message's text blocks.
const notificationTaskId = (content: readonly unknown[]): string | undefined => {
  for (const block of content) {
    if (block === null || typeof block !== 'object') continue
    const text = (block as { readonly text?: unknown }).text
    if (typeof text !== 'string') continue
    const match = TASK_ID_TAG.exec(text)
    if (match?.[1] !== undefined) return match[1]
  }
  return undefined
}

// Each watcher sees the call and may hand back what to run on its output; a watcher that throws is skipped alone.
type CallEvent = { readonly tool: string; readonly tool_use_id?: string; readonly agentId?: string }

const watchCall = (tools: Tools, e: CallEvent): ((out: unknown) => void) => {
  const loop = e.agentId !== undefined ? { agentId: e.agentId } : {}
  const call = { ...callOf(tools, e), id: e.tool_use_id ?? '', ...loop }
  const ends: ((output: CallOutput) => void)[] = []
  for (const watcher of tools.watchers) {
    try {
      const end = watcher(call)
      if (end) ends.push(end)
    } catch {
      // A broken watcher only loses its own view of this call.
    }
  }
  return (out: unknown): void => {
    if (ends.length === 0) return
    const output = outputOf(out)
    for (const end of ends) {
      try {
        end(output)
      } catch {
        // As above: the call's result is the engine's either way.
      }
    }
  }
}

// The first label a labeller gives for a message row; one that throws is skipped, so the engine's row still draws.
const labelOf = (labellers: ReadonlySet<MessageLabeller>, row: MessageRow): string | undefined => {
  for (const labeller of labellers) {
    try {
      const label = labeller(row)
      if (label !== undefined && label !== '') return label
    } catch {
      // A broken labeller only loses its own label.
    }
  }
  return undefined
}

// Pure map copy adding or deleting one mod's entry; `update` must take each atom const directly for static checks.
function withKey<T>(all: Record<string, T>, key: string, value: T | null): Record<string, T> {
  const next = { ...all }
  if (value === null) delete next[key]
  else next[key] = value
  return next
}
// Every variable a mod reads; the engine refuses a non-literal name, so each entry spells its own call.
const envOf = ($: EngineInterface): ReadonlyMap<string, () => Promise<string | undefined>> =>
  new Map([
    ['CLAUDE_CODE_BIN', () => $.env.get('CLAUDE_CODE_BIN')],
    ['CLAUDE_CODE_AGENT', () => $.env.get('CLAUDE_CODE_AGENT')],
    ['CODEMODE', () => $.env.get('CODEMODE')],
  ])

const hostOf = ($: EngineInterface, commands: Map<string, Runner>, tools: Tools): Host => {
  const env = envOf($)
  return {
    process: {
      run: (argv, options) => run($, argv, options),
      stream: (argv, options) => stream($, argv, options),
    },
    env: { get: async name => env.get(name)?.() },
    session: {
      id: () => $.session.id(),
      onTaskNotification: listener => {
        tools.taskNotifiers.add(listener)
        return { dispose: () => void tools.taskNotifiers.delete(listener) }
      },
    },
    commands: {
      register: (spec, runner) => {
        commands.set(spec.name, runner)
        const registered = $.command.register(spec).catch(err => {
          $.ui.toast(`harness-mods: command /${spec.name} was not registered (${errorText(err)})`)
          return null
        })
        return {
          dispose: () => {
            if (commands.get(spec.name) === runner) commands.delete(spec.name)
            void registered.then(r => r?.dispose()).catch(() => undefined)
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
          registered: registered.then(r => r !== null),
          dispose: () =>
            void registered
              .then(r => {
                if (r === null) return
                tools.served.delete(r.tool)
                return r.dispose()
              })
              .catch(() => undefined),
        }
      },
      intercept: decide => {
        tools.deciders.add(decide)
        return { dispose: () => void tools.deciders.delete(decide) }
      },
      watch: watcher => {
        tools.watchers.add(watcher)
        return { dispose: () => void tools.watchers.delete(watcher) }
      },
    },
    agents: {
      list: async () =>
        (await $.agent.list()).map(a => ({
          id: a.id,
          status: a.status,
          name: a.name ?? '',
          type: a.type,
          description: a.description,
        })),
    },
    ui: {
      setBand: (key, lines) => void update($, bands, all => withKey(all, key, lines)).catch(() => undefined),
      setAgentRows: (key, rows) =>
        void update($, agentRows, all => withKey(all, key, rows === null ? null : { ...rows })).catch(() => undefined),
      labelMessages: labeller => {
        tools.labellers.add(labeller)
        return { dispose: () => void tools.labellers.delete(labeller) }
      },
      notify: text => $.ui.toast(text),
    },
    timers: {
      every: (ms, tick) => {
        const timer = $.clock.every(ms, tick)
        return { dispose: () => timer.cancel() }
      },
    },
  }
}

export const register: Register = on => {
  const commands = new Map<string, Runner>()
  const tools: Tools = {
    served: new Map(),
    deciders: new Set(),
    watchers: new Set(),
    taskNotifiers: new Set(),
    labellers: new Set(),
  }
  const loaded: Disposable[] = []

  // A headless run (`claude -p`, a dispatched leaf) has no prompt to draw above, so it loads no mod and polls nothing.
  // A start while mods are loaded is a fresh load of this plugin over the same session: nothing is loaded twice.
  on('session.start', async ($, e, next) => {
    if (!e.isInteractive || loaded.length > 0) return next(e)
    const host = hostOf($, commands, tools)
    for (const [name, mod] of MODS) {
      try {
        loaded.push(await mod(host))
      } catch (err) {
        $.ui.toast(`harness-mods: ${name}: ${errorText(err)}`)
      }
    }
    return next(e)
  })

  // `/clear` ends the conversation with no later session.start, so only an end that stops the process disposes.
  on('session.end', async (_$, e, next) => {
    if (KEEP_ON_END.has(e.reason)) return next(e)
    for (const item of loaded.splice(0).reverse()) item.dispose()
    return next(e)
  })

  on('command.run', async (_$, e, next) => {
    const runner = commands.get(e.command)
    return runner ? runner(e.args) : next(e)
  })

  // A refusal from a mod's interceptor reaches the model as the tool's error text. A guard that throws is skipped
  // by the engine and the call goes through: a broken check never blocks (R40).
  on('tool.call', async (_$, e, next) => {
    const call = callOf(tools, e)
    for (const decide of tools.deciders) {
      const verdict = decide(call)
      if (!verdict.allow) return { deny: verdict.reason }
    }
    if (tools.watchers.size === 0) return next(e)
    const ended = watchCall(tools, e)
    const out = await next(e)
    ended(out)
    return out
  })

  // Serves the tools a mod registered, after the permission check.
  on('tool.run', async (_$, e, next) => {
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

  // Observe task-notification deliveries so mods can clear finished native background Bash tasks.
  on('session.append', async (_$, e, next) => {
    if (e.origin.kind === 'task-notification' && tools.taskNotifiers.size > 0) {
      const taskId = notificationTaskId(e.message.content)
      if (taskId !== undefined) {
        for (const notify of tools.taskNotifiers) {
          try {
            notify(taskId)
          } catch {
            // A broken listener never interferes with message delivery.
          }
        }
      }
    }
    return next(e)
  })

  // A collapsed message from another agent is one dim line naming its sender; a mod's label follows the name.
  // The expanded row (ctrl+o) is the engine's own, and so is any row no labeller knows.
  on('ui.render', { component: 'UserMessage' }, async ($, e, next) => {
    const sender = e.props.from?.name
    if (e.props.isExpanded || sender === undefined) return next(e)
    const label = labelOf(tools.labellers, { sender, text: e.props.text })
    if (label === undefined) return next(e)
    const { Text } = $.ui.resolve(e)
    return <Text dimColor>{`Message from @${sender} ${label} (ctrl+o to expand)`}</Text>
  })

  // Append active subagent dispatches / background tasks as additional rows directly beneath the engine's
  // native `AgentRow`, leaving the native row intact. A read failure or empty list leaves the row unchanged.
  on('ui.render', { component: 'AgentRow' }, async ($, e, next) => {
    let extra: readonly string[] = []
    try {
      const all = await read($, agentRows)
      extra = Object.keys(all)
        .sort()
        .flatMap(key => all[key]?.[e.props.id] ?? [])
    } catch {
      extra = []
    }
    if (extra.length === 0) return next(e)
    const { Box, Text } = $.ui.resolve(e)
    return (
      <Box flexDirection="column">
        {await next(e)}
        {extra.map((line, i) => (
          <Text dimColor>{`${i === extra.length - 1 ? '└' : '├'} ● ${line}`}</Text>
        ))}
      </Box>
    )
  })
}
