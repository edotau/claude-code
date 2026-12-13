// Host surface every mod is given, plus the one way mods talk to the Go harness: running the
// `claude-code` CLI and reading its versioned JSON output. Mods never read the harness `state/` files.
//
// The host (the editor or agent runtime that loads a mod) provides the process, environment, session,
// command and UI capabilities below. Nothing here imports a runtime package, so the mods typecheck with
// no npm dependencies.

export type ProcessResult = {
  readonly exitCode: number
  readonly stdout: string
  readonly stderr: string
}

export type RunOptions = {
  readonly stdin?: string
  readonly timeoutMs?: number
  readonly cwd?: string
  readonly env?: Readonly<Record<string, string>>
}

// A long-running child: stdout arrives one line at a time; `done` settles when the child exits.
export type StreamHandle = {
  readonly lines: AsyncIterable<string>
  readonly done: Promise<ProcessResult>
  cancel(): void
}

export type CommandSpec = {
  readonly name: string
  readonly description: string
  readonly argumentHint?: string
}

export type CommandResult = { readonly text: string }

// Where a band's lines are drawn (`Host.ui.setBand`).
export type BandPlace = 'status' | 'prompt'

// How the typeahead presents one slash command (built-in, plugin, skill or MCP); `argumentHint` when it declares one.
export type CommandUsage = {
  readonly name: string
  readonly description: string
  readonly argumentHint?: string
}

export type ToolSpec = {
  readonly name: string
  readonly description: string
  readonly inputSchema: Readonly<Record<string, unknown>>
}

export type ToolCall = {
  readonly name: string
  readonly input: unknown
}

// What a tool-call interceptor decides: let the call through, or refuse it with a reason the model reads.
export type ToolVerdict = { readonly allow: true } | { readonly allow: false; readonly reason: string }

export type Disposable = { dispose(): void }

// A tool call as a watcher sees it: the call's id, and `agentId` when an engine subagent made it (absent on the
// main loop). `output` is what the tool printed; `background` is true when the call returned while its command
// went on running (a backgrounded Bash call), with `backgroundTaskId` naming that task.
export type WatchedCall = ToolCall & { readonly id: string; readonly agentId?: string }
export type CallOutput = {
  readonly text: string
  readonly background: boolean
  readonly backgroundTaskId?: string
}
export type CallWatcher = (call: WatchedCall) => ((output: CallOutput) => void) | void

// One engine agent of this session: its id, as tool calls and agent rows carry it, and where its loop stands.
// `name` is what a message row shows as its sender ('' when the call gave none, and the row then shows `type`).
export type AgentState = {
  readonly id: string
  readonly status: string
  readonly name: string
  readonly type: string
  readonly description: string
}

// A collapsed message row from another party, as a labeller sees it: the sender the row names and the body it carries.
// A labeller answers what to show after the sender's name; undefined leaves the engine's row as it is.
export type MessageRow = { readonly sender: string; readonly text: string }
export type MessageLabeller = (row: MessageRow) => string | undefined

// Predicate deciding whether a collapsed tool-output row should be drawn dimmed in the transcript.
export type ToolDimmer = (call: ToolCall) => boolean

// A registered tool; `registered` settles false when the host refused it, so a mod can skip what depends on it.
export type ToolHandle = Disposable & { readonly registered: Promise<boolean> }

// The prompt box: the draft and the caret's offset into it, in UTF-16 code units.
export type PromptBox = { readonly text: string; readonly cursor: number }
// A change of the box and who made it: the person's edit, an engine write no edit carried (an image paste lands
// so), the box emptied (a submit, `/clear`), or a recall, undo or plugin fill.
export type PromptChange = PromptBox & { readonly by: 'person' | 'engine' | 'clear' | 'other' }

// A child's whole stdout as bytes, for output that is not text; `isCut` when it passed `maxBytes`.
export type BytesResult = { readonly exitCode: number; readonly bytes: Uint8Array; readonly isCut: boolean }
export type BytesOptions = { readonly timeoutMs?: number; readonly maxBytes?: number }

export type FileEntry = { readonly name: string; readonly kind: 'file' | 'dir' | 'other'; readonly mtimeMs: number }

// One picture shown beside or above the prompt without the keyboard; with no `file` only `alt` is drawn.
// `file` is an absolute path to a whole PNG of `width` x `height` pixels.
export type Picture = {
  readonly title: string
  readonly alt: string
  readonly file?: string
  // A second, dimmer row under the alt, cut to one row: where the picture's file lies.
  readonly detail?: string
  readonly width: number
  readonly height: number
}

// One message row drawn inside the interactive chatroom terminal panel.
export type ChatroomLine = {
  readonly seq: number
  readonly clock: string
  readonly from: string
  readonly to: string
  readonly text: string
}

// Live state of the docked/inline chatroom terminal panel driven by the agents-chat mod.
export type ChatroomPane = {
  readonly title: string
  readonly target: string
  readonly rooms: readonly string[]
  readonly lines: readonly ChatroomLine[]
  readonly status?: string
  readonly focus?: boolean
  readonly onSend: (text: string) => void
  readonly onSelectTarget: (target: string) => void
  readonly onClose: () => void
}

// One clickable background-dispatch row drawn below the prompt hint line.
export type DispatchItem = {
  readonly id: string
  readonly agent: string
  readonly model: string
  readonly provider: string
  readonly task: string
  readonly status: string
  readonly age: string
  readonly tokens?: number
  readonly stopping?: boolean
}

// Inline expanded drawer drawn directly under an inspected dispatch row.
export type DispatchDetail = {
  readonly id: string
  readonly header: string
  readonly task: string
  readonly lines: readonly string[]
  readonly canStop: boolean
  readonly stopping?: boolean
}

// Live state of the interactive background-dispatch picker below the prompt hint line.
export type DispatchBand = {
  readonly rows: readonly DispatchItem[]
  readonly error?: string
  readonly expanded?: DispatchDetail
  readonly onToggle: (id: string | null) => void
  readonly onStop: (id: string) => void
}

// Answers the text to use in place of the one given; undefined keeps it.
export type TextRewrite = (text: string) => string | undefined

export type Host = {
  readonly process: {
    run(argv: readonly string[], options?: RunOptions): Promise<ProcessResult>
    stream(argv: readonly string[], options?: RunOptions): StreamHandle
    bytes(argv: readonly string[], options?: BytesOptions): Promise<BytesResult>
  }
  readonly files: {
    // Creates the file's directories as needed.
    write(path: string, bytes: Uint8Array): Promise<void>
    // One file or one empty directory.
    remove(path: string): Promise<void>
    // An empty list when the directory is missing.
    list(dir: string): Promise<readonly FileEntry[]>
  }
  readonly prompt: {
    read(): Promise<PromptBox>
    watch(listener: (change: PromptChange) => void): Disposable
    // Rewrites what one edit puts in the box (typed, pasted or dragged text) before it lands.
    onInput(rewrite: TextRewrite): Disposable
    // Rewrites a prompt's text as it is submitted, so the model reads what a token in the box stood for.
    onSubmit(rewrite: TextRewrite): Disposable
  }
  readonly env: {
    get(name: string): Promise<string | undefined>
  }
  readonly session: {
    id(): Promise<string>
    // Called whenever a background task notification arrives for this session or one of its subagents.
    onTaskNotification(listener: (taskId: string) => void): Disposable
  }
  readonly commands: {
    register(spec: CommandSpec, run: (args: string) => Promise<CommandResult>): Disposable
    // The command the person can run by `name` (no slash); null when none is listed under it.
    describe(name: string): Promise<CommandUsage | null>
  }
  readonly tools: {
    register(spec: ToolSpec, run: (input: unknown) => Promise<CommandResult>): ToolHandle
    intercept(decide: (call: ToolCall) => ToolVerdict): Disposable
    // Sees every tool call after the interceptors let it through; it can neither change nor refuse the call.
    watch(watcher: CallWatcher): Disposable
  }
  readonly agents: {
    list(): Promise<readonly AgentState[]>
  }
  readonly ui: {
    // Show (or with null, clear) a named block of lines; the same key replaces it. `status` (the default) draws it under
    // the status line while there is a row to spare, else above the prompt; `prompt` always draws it above the prompt.
    setBand(key: string, lines: readonly string[] | null, place?: BandPlace): void
    // Show (or with null, clear) the interactive background-dispatch picker rows below the prompt hint line.
    setDispatches(band: DispatchBand | null): void
    // Append (or with null, clear) additional child rows under each engine agent's native `AgentRow`, by agent id.
    // The native row itself stays untouched; a later call with the same key replaces the whole set.
    setAgentRows(key: string, rows: Readonly<Record<string, readonly string[]>> | null): void
    // Labels the one-line row of a message another agent sent; the expanded row is always the engine's own.
    labelMessages(labeller: MessageLabeller): Disposable
    // Dims the collapsed tool-output rows of calls matching `dimmer`; expanded (`ctrl+o`) and errored rows stay native.
    dimToolOutputs(dimmer: ToolDimmer): Disposable
    notify(text: string): void
    // Shows (or with null, hides) the one picture; a later call replaces it. Never takes the keyboard.
    setPicture(picture: Picture | null): void
    // Shows (or with null, closes) the interactive chatroom terminal panel; a later call updates its feed.
    setChatroom(pane: ChatroomPane | null): void
  }
  readonly timers: {
    every(ms: number, tick: () => void): Disposable
  }
}

// A mod's single entry point. It returns what to dispose when the host unloads it.
export type Mod = (host: Host) => Promise<Disposable> | Disposable

export const disposeAll = (items: readonly Disposable[]): Disposable => ({
  dispose() {
    for (const item of [...items].reverse()) item.dispose()
  },
})

// ---------------------------------------------------------------------------------------------------------
// CLI

// CLAUDE_CODE_BIN overrides the binary; otherwise `claude-code` is found on PATH. No owner path is assumed.
export const cliBinary = async (host: Host): Promise<string> => {
  const override = await host.env.get('CLAUDE_CODE_BIN')
  return override && override.trim() !== '' ? override.trim() : 'claude-code'
}

export const DEFAULT_TIMEOUT_MS = 10_000

export type Result<T> = { readonly ok: true; readonly value: T } | { readonly ok: false; readonly error: string }

export const ok = <T>(value: T): Result<T> => ({ ok: true, value })
export const fail = <T>(error: string): Result<T> => ({ ok: false, error })

export type JsonObject = { readonly [key: string]: unknown }

export const isObject = (value: unknown): value is JsonObject =>
  value !== null && typeof value === 'object' && !Array.isArray(value)

export const str = (value: unknown, fallback = ''): string => (typeof value === 'string' ? value : fallback)
export const num = (value: unknown, fallback = 0): number =>
  typeof value === 'number' && Number.isFinite(value) ? value : fallback
export const bool = (value: unknown): boolean => value === true
export const arr = (value: unknown): readonly unknown[] => (Array.isArray(value) ? value : [])

const parseJson = (text: string): Result<unknown> => {
  try {
    return ok(JSON.parse(text))
  } catch (err) {
    return fail(`invalid JSON (${err instanceof Error ? err.message : String(err)})`)
  }
}

// Accept a document only when its `schema` field is one this mod was written against.
export const checkSchema = (doc: unknown, accepted: readonly number[]): Result<JsonObject> => {
  if (!isObject(doc)) return fail('output is not a JSON object')
  const schema = doc['schema']
  if (typeof schema !== 'number') return fail('output has no numeric schema field')
  if (!accepted.includes(schema)) return fail(`unsupported schema ${schema} (want ${accepted.join(' or ')})`)
  return ok(doc)
}

export const parseDocument = (stdout: string, accepted: readonly number[]): Result<JsonObject> => {
  const parsed = parseJson(stdout.trim())
  return parsed.ok ? checkSchema(parsed.value, accepted) : fail(parsed.error)
}

const firstLine = (text: string): string => text.trim().split('\n')[0] ?? ''

// Run `claude-code <args>` and return its stdout document after the schema check.
export const runDocument = async (
  host: Host,
  args: readonly string[],
  accepted: readonly number[],
  options: RunOptions = {},
): Promise<Result<JsonObject>> => {
  const argv = [await cliBinary(host), ...args]
  let ran: ProcessResult
  try {
    ran = await host.process.run(argv, { timeoutMs: DEFAULT_TIMEOUT_MS, ...options })
  } catch (err) {
    return fail(`could not run ${argv[0]} (${err instanceof Error ? err.message : String(err)})`)
  }
  if (ran.exitCode !== 0) {
    const why = firstLine(ran.stderr) || firstLine(ran.stdout) || `exit ${ran.exitCode}`
    return fail(`${args.slice(0, 2).join(' ')}: ${why}`)
  }
  return parseDocument(ran.stdout, accepted)
}

export const errorText = (err: unknown): string => (err instanceof Error ? err.message : String(err))
