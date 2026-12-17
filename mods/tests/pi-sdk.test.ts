import { describe, expect, test } from 'claude-code/testing'

import type { Host } from '../shared/host'
import {
  isPiExtensionAPI,
  type ExtensionAPI,
  type ExtensionContext,
  type PiCommandSpec,
  type PiProviderConfig,
  type PiToolDefinition,
  type PiVirtualModelSpec,
} from '../shared/pi'
import { HarnessIPCClient, harnessEnv, type PiSocket, type PiSocketTransport } from '../shared/pi_ipc'
import { PI_TOOL_NAMES, installPiTools } from '../shared/pi_tools'
import { OPS_PROVIDER, installPiTurn, unapprovedRefs } from '../shared/pi_turn'

type Frame = { readonly schema: number; readonly id: number; readonly op: string; readonly args: Record<string, unknown> }
type Answer = { readonly ok: boolean; readonly result?: unknown; readonly error?: string }

class FakeSocket implements PiSocket {
  readonly sent: Frame[] = []
  private data: (chunk: string) => void = () => undefined
  private closed: (reason?: Error) => void = () => undefined
  private readonly onFrame: (frame: Frame, socket: FakeSocket) => void
  constructor(onFrame: (frame: Frame, socket: FakeSocket) => void) {
    this.onFrame = onFrame
  }
  write(line: string): void {
    for (const text of line.split('\n').filter(part => part !== '')) {
      const frame = JSON.parse(text) as Frame
      this.sent.push(frame)
      this.onFrame(frame, this)
    }
  }
  close(): void {
    this.closed()
  }
  onData(listener: (chunk: string) => void): void {
    this.data = listener
  }
  onClose(listener: (reason?: Error) => void): void {
    this.closed = listener
  }
  push(chunk: string): void {
    this.data(chunk)
  }
  reply(id: number, answer: Answer): void {
    this.data(JSON.stringify({ schema: 1, id, ...answer }) + '\n')
  }
  drop(reason?: Error): void {
    this.closed(reason)
  }
}

class FakeTransport implements PiSocketTransport {
  readonly sockets: FakeSocket[] = []
  private readonly onFrame: (frame: Frame, socket: FakeSocket) => void
  constructor(onFrame: (frame: Frame, socket: FakeSocket) => void = () => undefined) {
    this.onFrame = onFrame
  }
  async connect(): Promise<PiSocket> {
    const socket = new FakeSocket(this.onFrame)
    this.sockets.push(socket)
    return socket
  }
  frames(): Frame[] {
    return this.sockets.flatMap(socket => socket.sent).filter(frame => frame.op !== 'hello')
  }
}

const autoServer = (answer: (frame: Frame) => Answer) =>
  new FakeTransport((frame, socket) => {
    void Promise.resolve().then(() => socket.reply(frame.id, answer(frame)))
  })

const clientOf = (transport: PiSocketTransport, timeoutMs?: number): HarnessIPCClient =>
  new HarnessIPCClient({ path: '/tmp/ipc.sock', transport, timeoutMs })

const failure = async (run: Promise<unknown>): Promise<string> => {
  try {
    await run
    return ''
  } catch (error) {
    return error instanceof Error ? error.message : String(error)
  }
}

const tick = (): Promise<void> => Promise.resolve().then(() => Promise.resolve())

describe('HarnessIPCClient NDJSON correlation', () => {
  test('settles concurrent calls by frame id across out-of-order and split replies', async () => {
    const transport = new FakeTransport()
    const client = clientOf(transport)
    const calls = [client.call('a'), client.call('b'), client.call('c')]
    await tick()
    const socket = transport.sockets[0]
    expect(transport.sockets.length).toBe(1)
    if (socket === undefined) return
    expect(socket.sent.map(frame => frame.op)).toEqual(['a', 'b', 'c'])
    const [first, second, third] = socket.sent.map(frame => frame.id)
    const line = (id: number | undefined, result: string): string => JSON.stringify({ id, ok: true, result }) + '\n'
    socket.push(line(third, 'C') + line(first, 'A').slice(0, 10))
    socket.push(line(first, 'A').slice(10) + 'not json\n' + line(second, 'B'))
    expect(await Promise.all(calls)).toEqual(['A', 'B', 'C'])
  })

  test('rejects only the call whose reply is an error frame', async () => {
    const transport = autoServer(frame => (frame.op === 'bad' ? { ok: false, error: 'boom' } : { ok: true, result: frame.op }))
    const client = clientOf(transport)
    const [good, bad] = await Promise.all([client.call('good'), failure(client.call('bad'))])
    expect(good).toBe('good')
    expect(bad).toBe('boom')
  })

  test('disconnect fails every pending call, then the next call reconnects', async () => {
    const transport = new FakeTransport()
    const client = clientOf(transport)
    const pending = [failure(client.call('a')), failure(client.call('b'))]
    await tick()
    transport.sockets[0]?.drop(new Error('reset'))
    const messages = await Promise.all(pending)
    expect(messages).toEqual(['ipc: disconnected: reset', 'ipc: disconnected: reset'])
    const next = client.call('c')
    await tick()
    expect(transport.sockets.length).toBe(2)
    const socket = transport.sockets[1]
    socket?.reply(socket.sent[0]?.id ?? 0, { ok: true, result: 'again' })
    expect(await next).toBe('again')
  })

  test('times out an unanswered call and rejects when no socket path is set', async () => {
    const client = clientOf(new FakeTransport(), 5)
    expect(await failure(client.call('slow'))).toBe('ipc: slow timed out after 5ms')
    const unset = new HarnessIPCClient({ path: '', transport: new FakeTransport() })
    expect((await failure(unset.call('x'))).includes('CLAUDE_CODE_PI_IPC_SOCK')).toBe(true)
  })

  test('close fails waiting calls', async () => {
    const client = clientOf(new FakeTransport())
    const pending = failure(client.call('a'))
    await tick()
    client.close()
    expect(await pending).toBe('ipc: client closed')
  })
})

type FakePi = ExtensionAPI & {
  readonly tools: PiToolDefinition[]
  readonly commands: Map<string, PiCommandSpec>
  readonly handlers: Map<string, ((event: never, ctx: ExtensionContext) => unknown)[]>
  readonly providers: Map<string, PiProviderConfig>
  readonly virtuals: PiVirtualModelSpec[]
  readonly phases: string[]
  active: string[]
}

const fakePi = (): FakePi => {
  const pi = {
    tools: [] as PiToolDefinition[],
    commands: new Map<string, PiCommandSpec>(),
    handlers: new Map<string, ((event: never, ctx: ExtensionContext) => unknown)[]>(),
    providers: new Map<string, PiProviderConfig>(),
    virtuals: [] as PiVirtualModelSpec[],
    phases: [] as string[],
    active: ['read', 'bash', 'write', 'edit', 'grep'],
    on(event: string, handler: (event: never, ctx: ExtensionContext) => unknown) {
      pi.handlers.set(event, [...(pi.handlers.get(event) ?? []), handler])
    },
    registerCommand: (name: string, spec: PiCommandSpec) => void pi.commands.set(name, spec),
    registerTool: (definition: PiToolDefinition) => void pi.tools.push(definition),
    registerProvider: (name: string, config: PiProviderConfig) => void pi.providers.set(name, config),
    registerVirtualModel: (spec: PiVirtualModelSpec) => void pi.virtuals.push(spec),
    setVirtualPhase: (id: string, phase: string) => void pi.phases.push(`${id}:${phase}`),
    getActiveTools: () => pi.active,
    setActiveTools: (names: readonly string[]) => {
      pi.active = [...names]
    },
  }
  return pi as unknown as FakePi
}

const notes: string[] = []

const fakeCtx = (known: readonly string[] = []): ExtensionContext =>
  ({
    hasUI: false,
    cwd: '/repo',
    ui: { notify: (message: string) => void notes.push(message) },
    modelRegistry: {
      find: (provider: string, id: string) => (known.includes(`${provider}/${id}`) ? { id } : undefined),
    },
  }) as unknown as ExtensionContext

const fire = async (pi: FakePi, event: string, payload: unknown, ctx: ExtensionContext = fakeCtx()): Promise<unknown> => {
  let last: unknown
  for (const handler of pi.handlers.get(event) ?? []) {
    const out = await handler(payload as never, ctx)
    if (out !== undefined) last = out
  }
  return last
}

const run = (pi: FakePi, name: string, args: string, ctx: ExtensionContext = fakeCtx()): Promise<void> =>
  Promise.resolve(pi.commands.get(name)?.handler(args, ctx))

describe('installPiTools dual runtime', () => {
  const toolServer = () => autoServer(frame => ({ ok: true, result: { text: `ran ${String(frame.args['name'])}`, is_error: false } }))

  test('registers the eight harness tools on a Pi ExtensionAPI and executes them over IPC', async () => {
    const pi = fakePi()
    const transport = toolServer()
    installPiTools(pi, clientOf(transport))
    expect(pi.tools.map(tool => tool.name)).toEqual([...PI_TOOL_NAMES])
    expect(PI_TOOL_NAMES).toEqual([
      'glob', 'websearch', 'graph_slice', 'ctx_search', 'run_goroutines', 'ctx_batch', 'verify_changes', 'run_script',
    ])
    const glob = pi.tools.find(tool => tool.name === 'glob')
    const out = await glob?.execute('id-1', { pattern: '**/*.go' })
    expect(out).toEqual({ content: [{ type: 'text', text: 'ran glob' }] })
    expect(transport.frames().map(frame => frame.op)).toEqual(['tool'])
    const sid = harnessEnv()['CLAUDE_CODE_DISPATCH_ID']?.trim()
    const session = sid ? { session_id: sid } : {}
    expect(transport.frames()[0]?.args).toEqual({ name: 'glob', input: { pattern: '**/*.go' }, ...session })
    const search = pi.tools.find(tool => tool.name === 'ctx_search')
    const parameters = search?.parameters as { properties: Record<string, { type: string }> }
    expect(parameters.properties['delta']?.type).toBe('boolean')
    await search?.execute('id-delta', { query: 'needle', delta: true })
    expect(transport.frames()[1]?.args).toEqual({ name: 'ctx_search', input: { query: 'needle', delta: true }, ...session })
  })

  test('keeps tool request session identities separate on one IPC client', async () => {
    const transport = toolServer()
    const client = clientOf(transport)
    await client.tool('ctx_search', { query: 'needle', delta: true }, undefined, '/one', 'session-one')
    await client.tool('ctx_search', { query: 'needle', delta: true }, undefined, '/two', 'session-two')
    expect(transport.frames().map(frame => frame.args)).toEqual([
      { name: 'ctx_search', input: { query: 'needle', delta: true }, cwd: '/one', session_id: 'session-one' },
      { name: 'ctx_search', input: { query: 'needle', delta: true }, cwd: '/two', session_id: 'session-two' },
    ])
    client.close()
  })

  test('refuses invalid input without a frame and reports server failures as error results', async () => {
    const pi = fakePi()
    const transport = new FakeTransport((frame, socket) => socket.reply(frame.id, { ok: false, error: 'daemon down' }))
    installPiTools(pi, clientOf(transport))
    const search = pi.tools.find(tool => tool.name === 'websearch')
    expect(await search?.execute('id-2', { query: '  ' })).toEqual({
      content: [{ type: 'text', text: 'websearch: query is required' }],
      isError: true,
    })
    expect(transport.frames().length).toBe(0)
    const batch = pi.tools.find(tool => tool.name === 'ctx_batch')
    expect(await batch?.execute('id-3', { commands: ['ls'] })).toEqual({
      content: [{ type: 'text', text: 'ctx_batch: daemon down' }],
      isError: true,
    })
  })

  test('registers the same tools on a Claude Code Host and disposes them', async () => {
    const registered: string[] = []
    const disposed: string[] = []
    const runners = new Map<string, (input: unknown) => Promise<{ text: string }>>()
    const host = {
      session: {},
      tools: {
        register: (spec: { name: string }, runTool: (input: unknown) => Promise<{ text: string }>) => {
          registered.push(spec.name)
          runners.set(spec.name, runTool)
          return { registered: Promise.resolve(true), dispose: () => void disposed.push(spec.name) }
        },
      },
    } as unknown as Host
    expect(isPiExtensionAPI(host)).toBe(false)
    const handle = installPiTools(host, clientOf(toolServer()))
    expect(registered).toEqual([...PI_TOOL_NAMES])
    expect(await runners.get('run_script')?.({ script: 'echo hi' })).toEqual({ text: 'ran run_script' })
    handle?.dispose()
    expect(disposed.length).toBe(PI_TOOL_NAMES.length)
  })
})

describe('installPiTurn', () => {
  const setup = (answer: (frame: Frame) => Answer = () => ({ ok: true, result: {} }), now: () => number = () => 1000) => {
    const pi = fakePi()
    const transport = autoServer(answer)
    installPiTurn(pi, { client: clientOf(transport), now })
    return { pi, transport }
  }

  test('registers commands and only the isolated harness-ops classifier provider', async () => {
    const { pi, transport } = setup(frame => ({ ok: true, result: { text: `class:${String(frame.args?.['text'])}` } }))
    expect([...pi.commands.keys()].sort()).toEqual(['handback-schema', 'phase', 'turn-setup'])
    expect([...pi.providers.keys()]).toEqual([OPS_PROVIDER])
    const config = pi.providers.get(OPS_PROVIDER)
    expect(config?.models.map(model => model.id)).toEqual(['classifier'])
    const stream = config?.streamSimple?.({ id: 'classifier' }, { messages: [{ role: 'user', content: 'is it safe' }] })
    const message = await stream?.result()
    expect(message?.content).toEqual([{ type: 'text', text: 'class:is it safe' }])
    expect(transport.frames()[0]?.op).toBe('classify')
  })

  test('turn-setup applies system text, headers, env, tools and handback, and session_start resets them', async () => {
    const { pi } = setup()
    const cfg = {
      system: 'be brief',
      headers: { 'x-dispatch': 'd1' },
      env: { PI_SDK_TEST_ENV: 'on' },
      disallow_write: true,
      codemode: 'on',
      handback: { name: 'handback', description: 'result', parameters: { type: 'object' } },
    }
    await run(pi, 'turn-setup', JSON.stringify(cfg))
    expect(pi.active.includes('write')).toBe(false)
    expect(pi.active.includes('handback')).toBe(true)
    expect(pi.active.includes('run_script')).toBe(true)
    expect(harnessEnv()['PI_SDK_TEST_ENV']).toBe('on')
    const done = await pi.tools.find(tool => tool.name === 'handback')?.execute('h', { ok: true })
    expect(done).toEqual({ content: [{ type: 'text', text: 'Hand-back recorded.' }], details: { ok: true }, terminate: true })
    expect(await fire(pi, 'before_agent_start', { systemPrompt: 'base' })).toEqual({ systemPrompt: 'base\n\nbe brief' })
    const headers: Record<string, string> = { keep: '1' }
    await fire(pi, 'before_provider_headers', { headers })
    expect(headers).toEqual({ keep: '1', 'x-dispatch': 'd1' })
    await fire(pi, 'session_start', {})
    expect(harnessEnv()['PI_SDK_TEST_ENV']).toBeUndefined()
    expect(await fire(pi, 'before_agent_start', { systemPrompt: 'base' })).toBeUndefined()
  })

  test('forwards tool_call and tool_result to the hook op, honouring deny, rewrite, masking and context', async () => {
    const { pi, transport } = setup(frame => {
      const payload = (frame.args?.['payload'] ?? {}) as Record<string, unknown>
      if (frame.args?.['event'] === 'PreToolUse' && payload['tool_name'] === 'bash') {
        return { ok: true, result: { hookSpecificOutput: { permissionDecision: 'deny', permissionDecisionReason: 'no bash' } } }
      }
      if (frame.args?.['event'] === 'PreToolUse') {
        return { ok: true, result: { systemMessage: 'pre note', hookSpecificOutput: { updatedInput: { path: 'safe' } } } }
      }
      return { ok: true, result: { hookSpecificOutput: { updatedToolOutput: 'masked' } } }
    })
    expect(await fire(pi, 'tool_call', { toolName: 'bash', toolCallId: 'c0', input: {} })).toEqual({ block: true, reason: 'no bash' })
    const input: Record<string, unknown> = { path: 'secret', extra: 1 }
    expect(await fire(pi, 'tool_call', { toolName: 'read', toolCallId: 'c1', input })).toBeUndefined()
    expect(input).toEqual({ path: 'safe' })
    const result = await fire(pi, 'tool_result', { toolName: 'read', toolCallId: 'c1', input, content: [{ type: 'text', text: 'raw' }] })
    expect(result).toEqual({ content: [{ type: 'text', text: 'masked\n\npre note' }] })
    await fire(pi, 'tool_result', { toolName: 'read', toolCallId: 'c2', isError: true, input, content: [{ type: 'text', text: 'oops' }] })
    const events = transport.frames().map(frame => frame.args['event'])
    expect(events).toEqual(['PreToolUse', 'PreToolUse', 'PostToolUse', 'PostToolUseFailure'])
    const before = transport.frames().length
    expect(await fire(pi, 'tool_call', { toolName: 'handback', toolCallId: 'h', input: {} })).toBeUndefined()
    expect(await fire(pi, 'tool_result', { toolName: 'handback', toolCallId: 'h', input: {} })).toBeUndefined()
    expect(transport.frames().length).toBe(before)
  })

  test('fails open when the hook op errors', async () => {
    const { pi } = setup(() => ({ ok: false, error: 'hookd gone' }))
    expect(await fire(pi, 'tool_call', { toolName: 'read', toolCallId: 'c', input: {} })).toBeUndefined()
    expect(await fire(pi, 'tool_result', { toolName: 'read', toolCallId: 'c', input: {}, content: [] })).toBeUndefined()
  })

  test('paces by turn budget and deadline through tool_call and turn_end', async () => {
    let clock = 1000
    const { pi, transport } = setup(undefined, () => clock)
    await run(pi, 'turn-setup', JSON.stringify({ max_turns: 2, deadline_ms: 10000 }))
    await fire(pi, 'before_agent_start', { systemPrompt: '' })
    await fire(pi, 'turn_start', { turnIndex: 0 })
    expect(await fire(pi, 'turn_end', { turnIndex: 0, toolResults: [] })).toBeUndefined()
    expect(await fire(pi, 'turn_end', { turnIndex: 0, toolResults: [{}] })).toBeUndefined()
    clock = 6000
    const half = (await fire(pi, 'turn_end', { turnIndex: 0, toolResults: [{}] })) as { entries: { customType: string; content: string }[] }
    expect(half.entries[0]?.customType).toBe('harness-pacing')
    expect(half.entries[0]?.content).toContain('wrap up remaining work promptly')
    clock = 9000
    const late = (await fire(pi, 'turn_end', { turnIndex: 1, toolResults: [{}] })) as { entries: { content: string }[] }
    expect(late.entries[0]?.content).toContain('Tool-turn budget (2/2) reached')
    expect(late.entries[0]?.content).toContain('final answer now')
    await fire(pi, 'turn_start', { turnIndex: 2 })
    const blocked = (await fire(pi, 'tool_call', { toolName: 'read', toolCallId: 'p', input: {} })) as { block: boolean }
    expect(blocked.block).toBe(true)
    expect(transport.frames().length).toBe(0)
  })

  test('switches pre-approved virtual-model phases and routes compaction directly', async () => {
    const { pi } = setup()
    const spec = {
      id: 'harness-flow',
      phase: 'plan',
      phases: {
        plan: { provider: 'wire-profile', model: 'planner' },
        implement: { provider: 'wire-profile', model: 'coder' },
      },
      compaction: { provider: 'wire-profile', model: 'compactor' },
    }
    const ctx = fakeCtx(['wire-profile/planner', 'wire-profile/coder', 'wire-profile/compactor'])
    await run(pi, 'turn-setup', JSON.stringify({ virtual: spec }), ctx)
    expect(pi.virtuals.map(virtual => virtual.id)).toEqual(['harness-flow'])
    await run(pi, 'phase', 'implement', ctx)
    await run(pi, 'phase', 'ship-it', ctx)
    expect(pi.phases).toEqual(['harness-flow:implement'])
    expect(notes.pop()).toBe('phase ship-it refused')
    expect(await fire(pi, 'session_before_compact', {})).toEqual({ model: spec.compaction })
    expect([...pi.providers.keys()]).toEqual([OPS_PROVIDER])
  })

  test('refuses a virtual model whose refs are not already in models.json', async () => {
    const { pi } = setup()
    const spec = {
      id: 'harness-flow',
      phase: 'plan',
      phases: { plan: { provider: 'wire-profile', model: 'planner' }, implement: { provider: 'wire-profile', model: 'ghost' } },
    }
    const ctx = fakeCtx(['wire-profile/planner'])
    expect(unapprovedRefs(spec, ctx)).toEqual(['wire-profile/ghost'])
    await run(pi, 'turn-setup', JSON.stringify({ virtual: spec }), ctx)
    expect(pi.virtuals.length).toBe(0)
    expect(notes.pop()).toBe('virtual model harness-flow refused: wire-profile/ghost')
    await run(pi, 'phase', 'implement', ctx)
    expect(pi.phases.length).toBe(0)
    expect(await fire(pi, 'session_before_compact', {})).toBeUndefined()
  })
})
