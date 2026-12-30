// Per-turn Pi extension: /turn-setup, handback tool, trace headers, hook forwarding, pacing, ops classifier, phases.

import {
  assistantText,
  type ExtensionAPI,
  type ExtensionContext,
  type PiAssistantEventStream,
  type PiAssistantMessage,
  type PiLlmContext,
  type PiModelRef,
  type PiSessionEntry,
  type PiStreamEvent,
  type PiToolCallEvent,
  type PiToolCallVerdict,
  type PiToolDefinition,
  type PiToolResultEvent,
  type PiTurnEndEvent,
  type PiVirtualModelSpec,
} from './pi'
import { asError, harnessEnv, recordOf, type HarnessIPCClient } from './pi_ipc'
import { PI_EXEC_TOOLS, PI_SEARCH_TOOLS } from './pi_tools'

/** Name of the worker command that sets the current turn's system text, headers, tools, pacing and handback. */
export const TURN_SETUP_COMMAND = 'turn-setup'

/** Name of the worker command that registers the handback tool alone. */
export const HANDBACK_COMMAND = 'handback-schema'

/** Name of the worker command that switches the virtual model's phase. */
export const PHASE_COMMAND = 'phase'

/** Tool the model calls once with the stage's final result. */
export const HANDBACK_TOOL = 'handback'

/** Isolated provider holding only the ops classifier; chat providers in models.json are never registered here. */
export const OPS_PROVIDER = 'harness-ops'

/** Model id of the ops classifier inside OPS_PROVIDER. */
export const OPS_CLASSIFIER = 'classifier'

/** Placeholder endpoint Pi requires for custom models; streamSimple answers over the harness IPC, never this URL. */
export const OPS_BASE_URL = 'harness-ipc://ops'

/** One /turn-setup payload as the Go driver marshals it. */
export type TurnConfig = {
  readonly system?: string | undefined
  readonly headers?: Readonly<Record<string, string>> | undefined
  readonly env?: Readonly<Record<string, string>> | undefined
  readonly codemode?: string | undefined
  readonly allowed_tools?: readonly string[] | undefined
  readonly disallow_write?: boolean | undefined
  readonly max_turns?: number | undefined
  readonly deadline_ms?: number | undefined
  readonly handback?: Omit<PiToolDefinition, 'execute'> | undefined
  readonly virtual?: Omit<PiVirtualModelSpec, 'name'> | undefined
  readonly context_window?: number | undefined
  readonly max_output?: number | undefined
}

/** Live state of the current turn. */
export type TurnState = {
  system: string
  headers: Readonly<Record<string, string>>
  env: Readonly<Record<string, string>>
  maxTurns: number
  deadlineMs: number
  startedAt: number
  turnIndex: number
  virtual: Omit<PiVirtualModelSpec, 'name'> | undefined
  readOnly: boolean
}

/** Injectable collaborators of one install. */
export type PiTurnOptions = {
  readonly client: HarnessIPCClient
  readonly now?: (() => number) | undefined
}

type Runtime = {
  readonly pi: ExtensionAPI
  readonly client: HarnessIPCClient
  readonly now: () => number
  state: TurnState
  baseTools: readonly string[] | undefined
  hookWarned: boolean
}

const CUSTOM_TOOLS: readonly string[] = [HANDBACK_TOOL, 'codemode', ...PI_SEARCH_TOOLS, ...PI_EXEC_TOOLS]

const emptyState = (now: number): TurnState => ({
  system: '',
  headers: {},
  env: {},
  maxTurns: 0,
  deadlineMs: 0,
  startedAt: now,
  turnIndex: 0,
  virtual: undefined,
  readOnly: false,
})

/** Parses the JSON argument of /turn-setup; throws on anything that is not a JSON object. */
export const parseTurnConfig = (args: string): TurnConfig => {
  const value: unknown = JSON.parse(args)
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw new Error('turn config is not an object')
  return value as TurnConfig
}

/** Tools a read- or bash-capable set also gets; run_goroutines stays active for every tool turn. */
export const withReadExtras = (list: readonly string[]): string[] => {
  const out = [...list]
  const add = (names: readonly string[]): void => {
    for (const name of names) if (!out.includes(name)) out.push(name)
  }
  if (out.includes('read') || out.includes('grep') || out.includes('find')) add(PI_SEARCH_TOOLS)
  if (out.includes('bash')) add(PI_EXEC_TOOLS)
  if (out.length > 0 && !out.includes('run_goroutines')) out.push('run_goroutines')
  return out
}

/** The active tool set for one turn from the Pi base tools and the turn config. */
export const activeToolsFor = (base: readonly string[], cfg: TurnConfig): string[] => {
  const passthrough = [...PI_SEARCH_TOOLS, ...PI_EXEC_TOOLS]
  const allowed = cfg.allowed_tools
  let active = Array.isArray(allowed)
    ? [...new Set([...base.filter(name => allowed.includes(name)), ...allowed.filter(name => passthrough.includes(name))])]
    : withReadExtras(base)
  if (cfg.disallow_write === true) active = active.filter(name => name !== 'write' && name !== 'edit')
  if (active.length > 0 && !active.includes('run_goroutines')) active.push('run_goroutines')
  if (cfg.codemode === 'on') for (const name of ['codemode', 'run_goroutines', 'run_script']) if (!active.includes(name)) active.push(name)
  return active
}

const ensureBase = (rt: Runtime): readonly string[] => {
  rt.baseTools ??= rt.pi.getActiveTools().filter(name => !CUSTOM_TOOLS.includes(name))
  return rt.baseTools
}

const dropTurn = (rt: Runtime): void => {
  const base = ensureBase(rt)
  const env = harnessEnv()
  for (const name of Object.keys(rt.state.env)) delete env[name]
  delete env['CODEMODE']
  rt.pi.setActiveTools(withReadExtras(base))
  rt.state = emptyState(rt.now())
}

const registerHandback = (rt: Runtime, def: Omit<PiToolDefinition, 'execute'>): void => {
  rt.pi.registerTool({
    ...def,
    execute: (_id, params) => ({
      content: [{ type: 'text', text: 'Hand-back recorded.' }],
      details: params,
      terminate: true,
    }),
  })
  rt.pi.setActiveTools([...new Set([...rt.pi.getActiveTools(), HANDBACK_TOOL])])
}

const refsOf = (spec: Omit<PiVirtualModelSpec, 'name'>): PiModelRef[] => [
  ...Object.values(spec.phases),
  ...(spec.compaction === undefined ? [] : [spec.compaction]),
]

/** Names every ref of a virtual model that models.json does not already hold; empty when all are pre-approved. */
export const unapprovedRefs = (spec: Omit<PiVirtualModelSpec, 'name'>, ctx: ExtensionContext): string[] => {
  const registry = ctx.modelRegistry
  if (registry === undefined) return []
  return refsOf(spec)
    .filter(ref => ref.provider === OPS_PROVIDER || registry.find(ref.provider, ref.model) === undefined)
    .map(ref => `${ref.provider}/${ref.model}`)
}

const registerVirtual = (rt: Runtime, spec: Omit<PiVirtualModelSpec, 'name'>, ctx: ExtensionContext): void => {
  const missing = unapprovedRefs(spec, ctx)
  if (missing.length > 0 || typeof rt.pi.registerVirtualModel !== 'function') {
    ctx.ui.notify(`virtual model ${spec.id} refused: ${missing.join(', ') || 'unsupported by this Pi'}`, 'warning')
    return
  }
  rt.pi.registerVirtualModel(spec)
  rt.state.virtual = spec
}

/** Switches the virtual model to a pre-approved phase; false when no virtual model, unknown phase, or no Pi support. */
export const switchPhase = (pi: ExtensionAPI, state: TurnState, phase: string): boolean => {
  const spec = state.virtual
  if (spec === undefined || spec.phases[phase] === undefined || typeof pi.setVirtualPhase !== 'function') return false
  if (pi.setVirtualPhase(spec.id, phase) === false) return false
  state.virtual = { ...spec, phase }
  return true
}

/** Sizes the running model from the launched route, so compaction follows the real window and not a stale models.json. */
export const sizeModel = (model: object | undefined, cfg: TurnConfig): void => {
  if (model === undefined) return
  const window = cfg.context_window ?? 0
  const output = cfg.max_output ?? 0
  Object.assign(model, window > 0 ? { contextWindow: window } : {}, output > 0 ? { maxTokens: output } : {})
}

const applySetup = (rt: Runtime, cfg: TurnConfig, ctx: ExtensionContext): void => {
  const base = ensureBase(rt)
  rt.state = {
    ...emptyState(rt.now()),
    system: cfg.system ?? '',
    headers: cfg.headers ?? {},
    env: cfg.env ?? {},
    maxTurns: Math.max(0, cfg.max_turns ?? 0),
    deadlineMs: Math.max(0, cfg.deadline_ms ?? 0),
    readOnly: cfg.disallow_write === true,
  }
  const env = harnessEnv()
  Object.assign(env, rt.state.env)
  if (cfg.codemode === 'on') env['CODEMODE'] = 'on'
  rt.pi.setActiveTools(activeToolsFor(base, cfg))
  if (cfg.handback !== undefined) registerHandback(rt, cfg.handback)
  if (cfg.virtual !== undefined) registerVirtual(rt, cfg.virtual, ctx)
  sizeModel(ctx.model, cfg)
}

export const reasonOf = (reply: Readonly<Record<string, unknown>>): string => {
  const text = recordOf(reply['hookSpecificOutput'])['permissionDecisionReason']
  return typeof text === 'string' && text !== '' ? text : 'denied by settings.json'
}

export const hookContext = (reply: Readonly<Record<string, unknown>>): string =>
  [reply['systemMessage'], recordOf(reply['hookSpecificOutput'])['additionalContext']]
    .filter((text): text is string => typeof text === 'string' && text.trim() !== '' && !text.startsWith('rewrite: wrapped '))
    .map(text => text.trim())
    .join('\n\n')

export const textOfResult = (event: PiToolResultEvent): string =>
  (event.content ?? [])
    .filter(part => part.type === 'text' && typeof part.text === 'string')
    .map(part => part.text ?? '')
    .join('\n')

const warn = (line: string): void => {
  try {
    ;(globalThis as { process?: { stderr?: { write(s: string): unknown } } }).process?.stderr?.write(`${line}\n`)
  } catch {
    return
  }
}

const errorText = (error: unknown): string => (error instanceof Error ? error.message : 'unknown error')

const checkHello = async (rt: Runtime): Promise<void> => {
  try {
    const hello = await rt.client.hello(2_000)
    if (hello.schema !== 1) return warn(`harness: scan gate off for this pi session: server schema ${hello.schema}, client 1`)
    if (!hello.features.includes('hook')) warn('harness: scan gate off for this pi session: server lacks the hook op')
  } catch (error) {
    warn(`harness: scan gate off for this pi session: ${errorText(error)}`)
  }
}

const runHook = async (
  rt: Runtime,
  event: string,
  payload: Readonly<Record<string, unknown>>,
  ctx: ExtensionContext,
  timeoutMs: number,
): Promise<Readonly<Record<string, unknown>>> => {
  const base = {
    hook_event_name: event,
    session_id: harnessEnv()['CLAUDE_CODE_DISPATCH_ID'] ?? '',
    cwd: ctx.cwd,
    ...(rt.state.readOnly ? { permission_mode: 'plan' } : {}),
  }
  try {
    return await rt.client.hook(event, { ...base, ...payload }, timeoutMs)
  } catch (error) {
    if (!rt.hookWarned) {
      rt.hookWarned = true
      warn(`harness: hook ${event} skipped: ${errorText(error)}; tool calls run ungated`)
    }
    return {}
  }
}

const budgetReason = (rt: Runtime): string | undefined => {
  const { maxTurns, deadlineMs, turnIndex, startedAt } = rt.state
  const tail = 'do not call more tools; synthesize and return your final answer now.'
  if (maxTurns > 0 && turnIndex >= maxTurns) return `Turn budget (${maxTurns}) reached; ${tail}`
  if (deadlineMs > 0 && rt.now() - startedAt >= deadlineMs * 0.9) return `Wall-clock budget nearly exhausted; ${tail}`
  return undefined
}

const onToolCall = async (
  rt: Runtime,
  pending: Map<string, string>,
  event: PiToolCallEvent,
  ctx: ExtensionContext,
): Promise<PiToolCallVerdict | undefined> => {
  if (event.toolName === HANDBACK_TOOL) return undefined
  const reason = budgetReason(rt)
  if (reason !== undefined) return { block: true, reason }
  const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input }
  const reply = await runHook(rt, 'PreToolUse', call, ctx, 10_000)
  const out = recordOf(reply['hookSpecificOutput'])
  if (out['permissionDecision'] === 'deny' || out['permissionDecision'] === 'ask') return { block: true, reason: reasonOf(reply) }
  const updated = out['updatedInput']
  if (updated !== null && typeof updated === 'object' && !Array.isArray(updated) && event.input !== null && typeof event.input === 'object') {
    for (const key of Object.keys(event.input)) delete event.input[key]
    Object.assign(event.input, updated)
  }
  const note = hookContext(reply)
  if (note !== '' && event.toolCallId !== undefined) {
    if (pending.size >= 256) {
      const oldest = pending.keys().next().value
      if (oldest !== undefined) pending.delete(oldest)
    }
    pending.set(event.toolCallId, note)
  }
  return undefined
}

const onToolResult = async (
  rt: Runtime,
  pending: Map<string, string>,
  event: PiToolResultEvent,
  ctx: ExtensionContext,
): Promise<{ content: { readonly type?: string | undefined; readonly text?: string | undefined }[] } | undefined> => {
  if (event.toolName === HANDBACK_TOOL) return undefined
  const text = textOfResult(event)
  const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input }
  const reply =
    event.isError === true
      ? await runHook(rt, 'PostToolUseFailure', { ...call, error: text }, ctx, 15_000)
      : await runHook(rt, 'PostToolUse', { ...call, tool_response: text }, ctx, 15_000)
  const masked = recordOf(reply['hookSpecificOutput'])['updatedToolOutput']
  const id = event.toolCallId
  const pre = id === undefined ? '' : (pending.get(id) ?? '')
  if (id !== undefined) pending.delete(id)
  const extra = [pre, hookContext(reply)].filter(note => note !== '').join('\n\n')
  if (typeof masked !== 'string' && extra === '') return undefined
  const body = typeof masked === 'string' ? masked : text
  const merged = extra === '' ? body : body === '' ? extra : `${body}\n\n${extra}`
  const extras = (event.content ?? []).filter(part => part.type !== 'text')
  return { content: [{ type: 'text', text: merged }, ...extras] }
}

/** Supervisor notes for a turn that has used tool turns and wall-clock time; empty while there is room. */
export const pacingNotes = (state: TurnState, used: number, elapsedMs: number): string[] => {
  const notes: string[] = []
  if (state.maxTurns > 0 && used >= state.maxTurns) {
    notes.push(`Tool-turn budget (${used}/${state.maxTurns}) reached; do not call further tools, synthesize and return your final answer now.`)
  }
  if (state.deadlineMs <= 0 || state.startedAt <= 0) return notes
  const clock = `${(elapsedMs / 1000).toFixed(1)}s of ${(state.deadlineMs / 1000).toFixed(1)}s deadline elapsed`
  if (elapsedMs >= state.deadlineMs * 0.8) notes.push(`${clock} (>=80%); return your final answer now.`)
  else if (elapsedMs >= state.deadlineMs * 0.5) notes.push(`${clock}; wrap up remaining work promptly.`)
  return notes
}

const onTurnEnd = (rt: Runtime, event: PiTurnEndEvent): { entries: PiSessionEntry[] } | undefined => {
  if (!Array.isArray(event.toolResults) || event.toolResults.length === 0) return undefined
  const used = (event.turnIndex ?? rt.state.turnIndex) + 1
  const notes = pacingNotes(rt.state, used, rt.now() - rt.state.startedAt)
  if (notes.length === 0) return undefined
  const entry: PiSessionEntry = {
    type: 'custom_message',
    customType: 'harness-pacing',
    content: `Supervisor pacing notice: ${notes.join(' ')}`,
    display: false,
  }
  return { entries: [...(event.entries ?? []), entry] }
}

const classifierMessage = (text: string): PiAssistantMessage => ({
  role: 'assistant',
  content: [{ type: 'text', text }],
  stopReason: 'stop',
})

const lastUserText = (context: PiLlmContext): string => {
  const last = [...context.messages].reverse().find(message => message.role === 'user')
  if (last === undefined) return ''
  return typeof last.content === 'string' ? last.content : assistantText({ content: last.content })
}

/** Stream of one classifier answer fetched over IPC; a failed call yields an errored message, never a throw. */
export const classifierStream = (client: HarnessIPCClient, context: PiLlmContext): PiAssistantEventStream => {
  const result = client
    .call('classify', { system: context.systemPrompt ?? '', text: lastUserText(context) })
    .then(
      reply => classifierMessage(String(recordOf(reply)['text'] ?? '')),
      error => ({ ...classifierMessage(''), stopReason: 'error', errorMessage: asError(error).message }),
    )
  return {
    result: () => result,
    async *[Symbol.asyncIterator](): AsyncIterator<PiStreamEvent> {
      yield { type: 'done', partial: await result }
    },
  }
}

const registerClassifier = (pi: ExtensionAPI, client: HarnessIPCClient): void => {
  if (typeof pi.registerProvider !== 'function') return
  pi.registerProvider(OPS_PROVIDER, {
    api: OPS_PROVIDER,
    baseUrl: OPS_BASE_URL,
    models: [{ id: OPS_CLASSIFIER, name: 'Harness ops classifier', reasoning: false }],
    streamSimple: (_model, context) => classifierStream(client, context),
  })
}

const registerCommands = (rt: Runtime): void => {
  rt.pi.registerCommand(TURN_SETUP_COMMAND, {
    description: "Set this turn's system text, trace headers, codemode, tools, pacing, handback and phases",
    handler: (args, ctx) => applySetup(rt, parseTurnConfig(args), ctx),
  })
  rt.pi.registerCommand(HANDBACK_COMMAND, {
    description: 'Register handback for this turn',
    handler: args => registerHandback(rt, parseTurnConfig(args) as Omit<PiToolDefinition, 'execute'>),
  })
  rt.pi.registerCommand(PHASE_COMMAND, {
    description: "Switch the virtual model to a pre-approved phase, e.g. 'implement'",
    handler: (args, ctx) => {
      const phase = args.trim()
      if (!switchPhase(rt.pi, rt.state, phase)) ctx.ui.notify(`phase ${phase || '(none)'} refused`, 'warning')
    },
  })
}

const registerListeners = (rt: Runtime): void => {
  const pending = new Map<string, string>()
  rt.pi.on('session_start', () => {
    pending.clear()
    dropTurn(rt)
  })
  rt.pi.on('before_agent_start', event => {
    rt.state.startedAt = rt.now()
    rt.state.turnIndex = 0
    return rt.state.system === '' ? undefined : { systemPrompt: `${event.systemPrompt}\n\n${rt.state.system}` }
  })
  rt.pi.on('before_provider_headers', event => {
    Object.assign(event.headers, rt.state.headers)
  })
  rt.pi.on('turn_start', event => {
    if (typeof event.turnIndex === 'number') rt.state.turnIndex = event.turnIndex
  })
  rt.pi.on('tool_call', (event, ctx) => onToolCall(rt, pending, event, ctx))
  rt.pi.on('tool_result', (event, ctx) => onToolResult(rt, pending, event, ctx))
  rt.pi.on('turn_end', event => onTurnEnd(rt, event))
  rt.pi.on('session_before_compact', () => {
    const model = rt.state.virtual?.compaction
    return model === undefined ? undefined : { model }
  })
}

/** Installs the per-turn extension on a Pi ExtensionAPI. */
export const installPiTurn = (pi: ExtensionAPI, options: PiTurnOptions): void => {
  const now = options.now ?? Date.now
  const rt: Runtime = {
    pi,
    client: options.client,
    now,
    state: emptyState(now()),
    baseTools: undefined,
    hookWarned: false,
  }
  void checkHello(rt)
  registerCommands(rt)
  registerListeners(rt)
  registerClassifier(pi, rt.client)
}
