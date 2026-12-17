// Persistent NDJSON client for the harness IPC socket (CLAUDE_CODE_PI_IPC_SOCK); the transport is injected.

/** One request frame: a JSON line carrying a numeric correlation id, an operation, and its arguments. */
export type PiIPCRequest = {
  readonly schema: 1
  readonly id: number
  readonly op: string
  readonly args?: unknown
}

/** One reply frame: echoes the request id and carries either a result or an error text. */
export type PiIPCReply = {
  readonly schema?: number | undefined
  readonly id: number
  readonly ok: boolean
  readonly result?: unknown
  readonly error?: string | undefined
}

/** Text a harness tool printed, and whether the call failed. */
export type PiIPCToolResult = {
  readonly text: string
  readonly isError: boolean
}

/** Minimal duplex line socket the client needs; a test supplies a fake. */
export type PiSocket = {
  write(line: string): void
  close(): void
  onData(listener: (chunk: string) => void): void
  onClose(listener: (reason?: Error) => void): void
}

/** Opens a socket to a Unix-socket path. */
export type PiSocketTransport = {
  connect(path: string): Promise<PiSocket>
}

/** Options of one client: socket path, transport and default per-call timeout in milliseconds. */
export type PiIPCOptions = {
  readonly path?: string | undefined
  readonly transport: PiSocketTransport
  readonly timeoutMs?: number | undefined
}

type Pending = {
  readonly resolve: (value: unknown) => void
  readonly reject: (error: Error) => void
  timer?: unknown
}

type Timers = {
  setTimeout?: (fn: () => void, ms: number) => unknown
  clearTimeout?: (handle: unknown) => void
}

/** Default ceiling for one IPC call; the longest harness tool runs up to ten minutes. */
export const DEFAULT_IPC_TIMEOUT_MS = 700_000

const ownEnv: Record<string, string | undefined> = {}

/** The process environment as a plain record; one module-level record when the runtime exposes none. */
export const harnessEnv = (): Record<string, string | undefined> =>
  (globalThis as { process?: { env?: Record<string, string | undefined> } }).process?.env ?? ownEnv

/** The Unix-socket path the Go harness serves IPC on, or '' when unset. */
export const ipcSocketPath = (env: Readonly<Record<string, string | undefined>> = harnessEnv()): string =>
  (env['CLAUDE_CODE_PI_IPC_SOCK'] ?? '').trim()

/** Normalises a thrown value to an Error. */
export const asError = (value: unknown): Error => (value instanceof Error ? value : new Error(String(value)))

/** The value as a plain record, or an empty record for anything else. */
export const recordOf = (value: unknown): Readonly<Record<string, unknown>> =>
  value !== null && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : {}

const parseReply = (line: string): PiIPCReply | undefined => {
  if (line.trim() === '') return undefined
  try {
    const value: unknown = JSON.parse(line)
    if (value === null || typeof value !== 'object') return undefined
    const frame = value as Partial<PiIPCReply>
    if (typeof frame.id !== 'number' || typeof frame.ok !== 'boolean') return undefined
    return frame as PiIPCReply
  } catch {
    return undefined
  }
}

const armTimer = (entry: Pending, timeoutMs: number, onTimeout: () => void): void => {
  const set = (globalThis as Timers).setTimeout
  if (timeoutMs > 0 && typeof set === 'function') entry.timer = set(onTimeout, timeoutMs)
}

const toolResultOf = (value: unknown): PiIPCToolResult => {
  const frame = recordOf(value)
  const text = typeof frame['text'] === 'string' ? frame['text'] : ''
  return { text, isError: frame['is_error'] === true }
}

/** One persistent connection multiplexing concurrent calls by frame id; reconnects lazily after a disconnect. */
export class HarnessIPCClient {
  private readonly options: PiIPCOptions
  private readonly pending = new Map<number, Pending>()
  private nextId = 1
  private buffer = ''
  private link: Promise<PiSocket> | undefined

  constructor(options: PiIPCOptions) {
    this.options = options
  }

  /** Sends one frame and settles with its reply result, an error reply, a timeout or a disconnect. */
  async call(op: string, args?: unknown, timeoutMs?: number): Promise<unknown> {
    const limit = timeoutMs ?? this.options.timeoutMs ?? DEFAULT_IPC_TIMEOUT_MS
    const socket = await this.connect()
    const id = this.nextId++
    return new Promise<unknown>((resolve, reject) => {
      const entry: Pending = { resolve, reject }
      this.pending.set(id, entry)
      armTimer(entry, limit, () => this.settle(id, new Error(`ipc: ${op} timed out after ${limit}ms`)))
      try {
        socket.write(JSON.stringify({ schema: 1, id, op, args }) + '\n')
      } catch (error) {
        this.settle(id, asError(error))
      }
    })
  }

  /** Runs one harness tool server-side; the reply carries the text the tool printed. */
  async tool(name: string, input: unknown, timeoutMs?: number, cwd?: string, sessionId?: string): Promise<PiIPCToolResult> {
    const args = { name, input, ...(cwd ? { cwd } : {}), ...(sessionId ? { session_id: sessionId } : {}) }
    return toolResultOf(await this.call('tool', args, timeoutMs))
  }

  /** Runs one hook event through .hookd server-side and returns its decoded JSON reply. */
  async hook(event: string, payload: unknown, timeoutMs?: number): Promise<Readonly<Record<string, unknown>>> {
    return recordOf(await this.call('hook', { event, payload, timeout_ms: timeoutMs ?? 0 }, timeoutMs))
  }

  /** Asks the server for its schema and served ops; rejects on an error reply or a timeout. */
  async hello(timeoutMs?: number): Promise<{ readonly schema: number; readonly features: readonly string[] }> {
    const reply = recordOf(await this.call('hello', undefined, timeoutMs))
    const features = Array.isArray(reply['features']) ? reply['features'].filter((f): f is string => typeof f === 'string') : []
    return { schema: typeof reply['schema'] === 'number' ? reply['schema'] : 0, features }
  }

  /** Closes the connection and fails every call still waiting. */
  close(): void {
    const link = this.link
    this.link = undefined
    this.failAll(new Error('ipc: client closed'))
    if (link !== undefined) void link.then(socket => socket.close(), () => undefined)
  }

  private connect(): Promise<PiSocket> {
    if (this.link !== undefined) return this.link
    const path = this.options.path ?? ipcSocketPath()
    if (path === '') return Promise.reject(new Error('ipc: CLAUDE_CODE_PI_IPC_SOCK is not set'))
    const link: Promise<PiSocket> = this.options.transport.connect(path).then(socket => {
      this.buffer = ''
      socket.onData(chunk => this.onData(chunk))
      socket.onClose(reason => this.onClose(link, reason))
      return socket
    })
    link.catch(() => {
      if (this.link === link) this.link = undefined
    })
    this.link = link
    return link
  }

  private onData(chunk: string): void {
    const lines = (this.buffer + chunk).split('\n')
    this.buffer = lines.pop() ?? ''
    for (const line of lines) {
      const reply = parseReply(line)
      if (reply === undefined) continue
      if (reply.ok) this.settle(reply.id, undefined, reply.result)
      else this.settle(reply.id, new Error(reply.error ?? 'ipc: request failed'))
    }
  }

  private onClose(link: Promise<PiSocket>, reason?: Error): void {
    if (this.link !== link) return
    this.link = undefined
    this.buffer = ''
    this.failAll(new Error('ipc: disconnected' + (reason === undefined ? '' : `: ${reason.message}`)))
  }

  private failAll(error: Error): void {
    for (const id of [...this.pending.keys()]) this.settle(id, error)
  }

  private settle(id: number, error?: Error, value?: unknown): void {
    const entry = this.pending.get(id)
    if (entry === undefined) return
    this.pending.delete(id)
    const clear = (globalThis as Timers).clearTimeout
    if (entry.timer !== undefined && typeof clear === 'function') clear(entry.timer)
    if (error !== undefined) entry.reject(error)
    else entry.resolve(value)
  }
}
