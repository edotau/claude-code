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
  readonly allowNonZeroExit?: boolean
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

// What a tool-call rewriter hands back: the input keys to replace before the permission check, or undefined.
export type ToolRewrite = (call: ToolCall) => Promise<Readonly<Record<string, unknown>> | undefined>

export type Disposable = { dispose(): void }

// A tool call as a watcher sees it: the call's id, and `agentId` when an engine subagent made it (absent on the
// main loop). `output` is what the tool printed; `background` is true when the call returned while its command
// went on running (a backgrounded Bash call), with `backgroundTaskId` naming that task.
export type WatchedCall = ToolCall & { readonly id: string; readonly agentId?: string }
export type CallOutput = {
  readonly text: string
  readonly background: boolean
  readonly backgroundTaskId?: string
  readonly isError?: boolean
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
  readonly model?: string
}

// Launch receipt returned by Claude Code's `agent.spawn` hook after permission review.
export type AgentSpawnReceipt = {
  readonly toolUseId: string
  readonly agentId: string
  readonly subagentType: string
  readonly description: string
  readonly model: string
}

// Props surfaced to an `AgentRow` labeller so a mod can prefix the native row's inline label.
export type AgentRowView = {
  readonly id: string
  readonly type: string
  readonly description: string
  readonly label: string
  readonly status: string
  readonly model?: string
  readonly tokens: number
  readonly startedAt: number
  // Cells the row's body may fill; absent where the surface does not measure it.
  readonly width?: number
}
// One line drawn beneath an agent's row; `age` is drawn flush right.
export type AgentRowLine = { readonly text: string; readonly age?: string }
// `body`, when set, replaces the engine's columns (name, label, tokens, age) with one line of the mod's own.
export type AgentRowText = { readonly label: string; readonly body?: string }
export type AgentRowLabeller = (row: AgentRowView) => AgentRowText | undefined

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
export type SubmitRewrite = (text: string) => Promise<string | undefined> | string | undefined

// Live in-memory token, rate-limit, and prompt-cache metrics pushed by the engine at zero API token cost.
export type SessionMetrics = {
  readonly contextTokens?: number
  readonly contextWindow: number
  readonly contextPercent?: number
  readonly sevenDayPercent?: number
  readonly sevenDayResetsAt?: string
  readonly fiveHourPercent?: number
  readonly costUsd?: number
  readonly cacheWarm?: boolean
  readonly cacheTtl?: '5m' | '1h'
}

// In-process session state read without spawning child processes.
export type SessionSnapshot = {
  readonly cwd: string
  readonly model: string
  readonly metrics: SessionMetrics
}

// Viewport and turn state handed synchronously to the statusline renderer on every terminal redraw.
export type StatusLineFrame = {
  readonly columns: number
  readonly maxRows: number
  readonly isWorking: boolean
  readonly fallbackText: string | null
}

export type StatusLineRenderer = (frame: StatusLineFrame) => string | null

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
    // Absolute root directory of this plugin (`$.plugin.root`), or '' when unavailable.
    pluginRoot(): string
  }
  readonly prompt: {
    read(): Promise<PromptBox>
    watch(listener: (change: PromptChange) => void): Disposable
    // Rewrites what one edit puts in the box (typed, pasted or dragged text) before it lands.
    onInput(rewrite: TextRewrite): Disposable
    // Rewrites a prompt's text as it is submitted, so the model reads what a token in the box stood for.
    onSubmit(rewrite: SubmitRewrite): Disposable
  }
  readonly env: {
    get(name: string): Promise<string | undefined>
  }
  readonly session: {
    id(): Promise<string>
    // In-process read of cwd, active model id, and free live context/rate-limit metrics.
    snapshot(): Promise<SessionSnapshot>
    // Pushed in-memory whenever an API response moves context, rate-limit, cost, or prompt-cache figures.
    onMeasure(listener: (metrics: SessionMetrics) => void): Disposable
    // Fired on turn boundaries, /model changes, /compact, /clear, and /resume.
    onStateChange(listener: () => void): Disposable
    // Called whenever a background task notification arrives for this session or one of its subagents.
    onTaskNotification(listener: (taskId: string) => void): Disposable
    // Triggers conversation compaction between turns; resolves true when compacted, false if skipped or rejected.
    compact(instructions?: string): Promise<boolean>
    // Fired when a main-thread turn starts, before between-turn work may run.
    onTurnStart?(listener: () => void): Disposable
    // Fired once after each completed main-thread turn.
    onTurnComplete(listener: () => void): Disposable
    // Fired when the conversation compacts or swaps (/compact, /clear, /resume, /branch).
    onReset(listener: () => void): Disposable
  }
  readonly commands: {
    register(spec: CommandSpec, run: (args: string) => Promise<CommandResult>): Disposable
    // The command the person can run by `name` (no slash); null when none is listed under it.
    describe(name: string): Promise<CommandUsage | null>
  }
  readonly tools: {
    register(spec: ToolSpec, run: (input: unknown) => Promise<CommandResult>): ToolHandle
    intercept(decide: (call: ToolCall) => ToolVerdict): Disposable
    // Changes a call's input after the interceptors and before the permission check, so a review sees what runs.
    rewrite(rewrite: ToolRewrite): Disposable
    // Sees every tool call after the interceptors let it through; it can neither change nor refuse the call.
    watch(watcher: CallWatcher): Disposable
  }
  readonly agents: {
    list(): Promise<readonly AgentState[]>
    // Fired after `agent.spawn` resolves with an exact agentId and launched model.
    onSpawn(listener: (receipt: AgentSpawnReceipt) => void): Disposable
  }
  readonly ui: {
    // Show (or with null, clear) a named block of lines; the same key replaces it. `status` (the default) draws it under
    // the status line while there is a row to spare, else above the prompt; `prompt` always draws it above the prompt.
    setBand(key: string, lines: readonly string[] | null, place?: BandPlace): void
    // Show (or with null, clear) the interactive background-dispatch picker rows below the prompt hint line.
    setDispatches(band: DispatchBand | null): void
    // Append (or with null, clear) additional child rows under each engine agent's native `AgentRow`, by agent id.
    // The native row itself stays untouched; a later call with the same key replaces the whole set.
    setAgentRows(key: string, rows: Readonly<Record<string, readonly AgentRowLine[]>> | null): void
    // Rewrites the inline `label` shown beside an engine agent's name on its native `AgentRow`; undefined keeps native.
    labelAgentRows(labeller: AgentRowLabeller): Disposable
    // Labels the one-line row of a message another agent sent; the expanded row is always the engine's own.
    labelMessages(labeller: MessageLabeller): Disposable
    // Dims the collapsed tool-output rows of calls matching `dimmer`; expanded (`ctrl+o`) and errored rows stay native.
    dimToolOutputs(dimmer: ToolDimmer): Disposable
    notify(text: string): void
    // Shows (or with null, hides) the one picture; a later call replaces it. Never takes the keyboard.
    setPicture(picture: Picture | null): void
    // Shows (or with null, closes) the interactive chatroom terminal panel; a later call updates its feed.
    setChatroom(pane: ChatroomPane | null): void
    // Registers the synchronous statusline renderer; disposing restores native/command rendering.
    setStatusLine(render: StatusLineRenderer | null): Disposable
    // Schedules a statusline redraw after asynchronous state changes.
    invalidateStatusLine(): void
  }
  readonly timers: {
    every(ms: number, tick: () => void): Disposable
    after(ms: number, tick: () => void): Disposable
  }
}

export type Runner = (args: string) => Promise<CommandResult>

// What the hooks in `register` consult: runners by command name, tools by the name the engine lists them under
// (the spec's own name kept beside it, which is what a mod's interceptor sees), and the live interceptors.
type Served = { readonly name: string; readonly run: (input: unknown) => Promise<CommandResult> }
export type Tools = {
  readonly served: Map<string, Served>
  readonly deciders: Set<(call: ToolCall) => ToolVerdict>
  readonly rewriters: Set<ToolRewrite>
  readonly watchers: Set<CallWatcher>
  readonly taskNotifiers: Set<(taskId: string) => void>
  readonly spawnListeners: Set<(receipt: AgentSpawnReceipt) => void>
  readonly agentRowLabellers: Set<AgentRowLabeller>
  readonly labellers: Set<MessageLabeller>
  readonly dimmers: Set<ToolDimmer>
  readonly dimmedCalls: Map<string, ToolCall>
  readonly promptWatchers: Set<(change: PromptChange) => void>
  // Each command as the typeahead last listed it (`command.describe`), by name without the slash.
  readonly described: Map<string, CommandUsage>
  readonly inputRewrites: Set<TextRewrite>
  readonly submitRewrites: Set<SubmitRewrite>
  readonly view: View
  readonly chatroom: ChatroomView
  readonly dispatches: DispatchView
  // Where the band's lines are drawn: under the status line while it has a row to spare, else above the prompt.
  readonly band: { underStatus: boolean }
  // Band keys set with place `prompt`: always drawn above the prompt, never under the status line.
  readonly promptBands: Set<string>
  readonly statusLine: { render: StatusLineRenderer | null }
  readonly measureListeners: Set<(metrics: SessionMetrics) => void>
  readonly stateListeners: Set<() => void>
  readonly turnStartListeners: Set<() => void>
  readonly turnListeners: Set<() => void>
  readonly resetListeners: Set<() => void>
}

// The one picture a mod shows: `docked` while the pane draws it, `dismissed` once the person closed that pane.
export type View = { picture: Picture | null; docked: boolean; dismissed: Picture | null; queue: Promise<void> }

export type ChatroomView = {
  pane: ChatroomPane | null
  open: boolean
  focusReq: number
  focusDone: number
  draftSeq: number
  title: string
  queue: Promise<void>
}

export type DispatchView = {
  band: DispatchBand | null
  selectedId: string | null
  promptEmpty: boolean
  engineHasManage: boolean
  footerColumns: number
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

const cliBinaryCache = new WeakMap<Host, Promise<string>>()

// CLAUDE_CODE_BIN overrides the binary; otherwise `claude-code` is found on PATH. Memoized per Host instance.
export const cliBinary = (host: Host): Promise<string> => {
  const cached = cliBinaryCache.get(host)
  if (cached !== undefined) return cached
  const pending = host.env.get('CLAUDE_CODE_BIN').then(override =>
    override && override.trim() !== '' ? override.trim() : 'claude-code',
  )
  cliBinaryCache.set(host, pending)
  return pending
}

export const DEFAULT_TIMEOUT_MS = 10_000

const hookdBinaryCache = new WeakMap<Host, Promise<string>>()

// `.hookd` sits beside `mods` in `<config dir>/bin`; launches put `mods` first in CLAUDE_CODE_PLUGIN_DIRS.
export const hookdBinary = (host: Host): Promise<string> => {
  const cached = hookdBinaryCache.get(host)
  if (cached !== undefined) return cached
  const pending = host.env.get('CLAUDE_CODE_PLUGIN_DIRS').then(raw => {
    const dirs = raw?.split(/[:,]/)[0]?.trim() ?? ''
    return dirs === '' ? '' : `${dirs.replace(/\/+$/, '').replace(/\/[^/]*$/, '')}/bin/.hookd`
  })
  hookdBinaryCache.set(host, pending)
  return pending
}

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
    if (options.allowNonZeroExit === true && ran.stdout.trim().startsWith('{')) {
      const parsed = parseDocument(ran.stdout, accepted)
      if (parsed.ok) return parsed
    }
    const why = firstLine(ran.stderr) || firstLine(ran.stdout) || `exit ${ran.exitCode}`
    return fail(`${args.slice(0, 2).join(' ')}: ${why}`)
  }
  return parseDocument(ran.stdout, accepted)
}

export const errorText = (err: unknown): string => (err instanceof Error ? err.message : String(err))

// ---------------------------------------------------------------------------------------------------------
// Terminal cell layout helpers shared by register.tsx and UI mods

const MAX_DISPATCH_WINDOW = 8

const WS_CONTROL = /[\r\n\t]/

export const cellsOf = (text: string): readonly string[] => Array.from(text.replace(/[\r\n\t]+/g, ' '))

// Counts display cells (collapsing control-whitespace runs) without allocating intermediate strings or arrays.
export const cellLen = (text: string): number => {
  let count = 0
  let inCtrl = false
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i)
    if (code === 0x09 || code === 0x0a || code === 0x0d) {
      if (!inCtrl) {
        count++
        inCtrl = true
      }
      continue
    }
    inCtrl = false
    if (code >= 0xd800 && code <= 0xdbff && i + 1 < text.length) {
      const low = text.charCodeAt(i + 1)
      if (low >= 0xdc00 && low <= 0xdfff) i++
    }
    count++
  }
  return count
}

export const clipCells = (text: string, max: number): string => {
  if (max <= 0) return ''
  if (text.length <= max && !WS_CONTROL.test(text)) return text
  const cells = cellsOf(text)
  return cells.length > max ? `${cells.slice(0, Math.max(0, max - 1)).join('')}…` : cells.join('')
}

export const formatCompactTokens = (n: number): string =>
  n >= 1_000_000 ? `${(n / 1_000_000).toFixed(1)}M` : n >= 1_000 ? `${(n / 1_000).toFixed(1)}k` : String(n)

// The longest roster agent name, so every row's model id starts in one column.
const AGENT_COLUMN = 8

// One row in the engine's own agent-row shape: `○ agent   model: task` and the runtime at the right edge.
export const formatDispatchRow = (item: DispatchItem, active: boolean, cols: number): string => {
  const glyph = active ? '❯ ' : '○ '
  const lead = `${glyph}${(item.agent || '?').padEnd(AGENT_COLUMN)}  ${item.model || '?'}`
  const state = item.stopping ? 'stopping' : item.status || 'running'
  const timing = [state === 'running' ? '' : state, item.age].filter(part => part !== '').join(' ')
  const tok = item.tokens !== undefined && item.tokens > 0 ? `↓ ${formatCompactTokens(item.tokens)}` : ''
  const shown = [timing, tok].filter(part => part !== '').join(' · ') || state
  const right = clipCells(shown, Math.max(12, Math.floor(cols * 0.45)))
  const availLeft = Math.max(12, cols - cellLen(right) - 2)
  const task = item.task.trim()
  const left =
    task !== '' && availLeft > cellLen(lead) + 3
      ? `${lead}: ${clipCells(task, availLeft - cellLen(lead) - 2)}`
      : clipCells(lead, availLeft)
  const gap = Math.max(2, cols - cellLen(left) - cellLen(right))
  return `${left}${' '.repeat(gap)}${right}`
}

export const dispatchWindow = (
  rows: readonly DispatchItem[],
  focusId: string | null,
): { readonly shown: readonly DispatchItem[]; readonly hidden: number } => {
  if (rows.length <= MAX_DISPATCH_WINDOW) return { shown: rows, hidden: 0 }
  const idx = focusId !== null ? rows.findIndex(r => r.id === focusId) : -1
  const start = idx < MAX_DISPATCH_WINDOW ? 0 : Math.min(rows.length - MAX_DISPATCH_WINDOW, idx - MAX_DISPATCH_WINDOW + 1)
  const shown = rows.slice(start, start + MAX_DISPATCH_WINDOW)
  return { shown, hidden: rows.length - shown.length }
}

export const dispatchFallbackLines = (band: DispatchBand | null): readonly string[] =>
  band === null
    ? []
    : [
        ...band.rows.slice(0, MAX_DISPATCH_WINDOW).map(r => {
          const head = [r.agent || '?', r.model || '?', ...(r.provider !== '' ? [r.provider] : [])].join(' · ')
          const tail = [r.stopping ? 'stopping' : r.status || 'running', r.age].filter(p => p !== '').join(' ')
          return `● ${head}${r.task !== '' ? `: ${r.task}` : ''} (${tail})`
        }),
        ...(band.rows.length > MAX_DISPATCH_WINDOW ? [`… ${band.rows.length - MAX_DISPATCH_WINDOW} more`] : []),
        ...(band.error !== undefined && band.error !== '' ? [band.error] : []),
      ]

export type MeasureSource = {
  readonly context: { readonly tokens?: number; readonly window: number; readonly percent?: number }
  readonly rateLimits: readonly { readonly kind: string; readonly percentUsed: number; readonly resetsAt?: string }[]
  readonly cost?: { readonly usd: number }
  readonly promptCache?: { readonly isWarm: boolean; readonly ttl: '5m' | '1h' }
}

export const metricsOf = (src: MeasureSource): SessionMetrics => {
  const seven = src.rateLimits.find(r => r.kind === 'seven_day')
  const five = src.rateLimits.find(r => r.kind === 'five_hour')
  return {
    contextWindow: src.context.window,
    ...(src.context.tokens !== undefined ? { contextTokens: src.context.tokens } : {}),
    ...(src.context.percent !== undefined ? { contextPercent: src.context.percent } : {}),
    ...(seven !== undefined ? { sevenDayPercent: seven.percentUsed } : {}),
    ...(seven?.resetsAt !== undefined ? { sevenDayResetsAt: seven.resetsAt } : {}),
    ...(five !== undefined ? { fiveHourPercent: five.percentUsed } : {}),
    ...(src.cost !== undefined ? { costUsd: src.cost.usd } : {}),
    ...(src.promptCache !== undefined ? { cacheWarm: src.promptCache.isWarm, cacheTtl: src.promptCache.ttl } : {}),
  }
}

export const notifyState = (listeners: ReadonlySet<() => void>): void => {
  for (const fn of listeners) {
    try {
      fn()
    } catch {
      // A broken state listener never disrupts the session lifecycle.
    }
  }
}

export const renderStatusText = (render: StatusLineRenderer | null, frame: StatusLineFrame): string | null => {
  if (render === null) return null
  try {
    return render(frame)
  } catch {
    return null
  }
}

const TASK_ID_TAG = /<task-id>([^<\s]+)<\/task-id>/

export const outputOf = (out: unknown): CallOutput => {
  const o = (out ?? {}) as {
    readonly result?: unknown
    readonly text?: unknown
    readonly is_error?: unknown
    readonly isError?: unknown
  }
  type BashRecord = {
    readonly stdout?: unknown
    readonly stderr?: unknown
    readonly backgroundTaskId?: unknown
    readonly is_error?: unknown
    readonly isError?: unknown
  }
  const res = (o.result ?? {}) as BashRecord
  const parts = [res.stdout, res.stderr, o.text].filter((p): p is string => typeof p === 'string' && p !== '')
  const bgId = typeof res.backgroundTaskId === 'string' && res.backgroundTaskId !== '' ? res.backgroundTaskId : undefined
  const isError = o.is_error === true || o.isError === true || res.is_error === true || res.isError === true
  return {
    text: parts.join('\n'),
    background: bgId !== undefined,
    ...(bgId !== undefined ? { backgroundTaskId: bgId } : {}),
    ...(isError ? { isError: true } : {}),
  }
}

export const notificationTaskId = (content: readonly unknown[]): string | undefined => {
  for (const block of content) {
    if (block === null || typeof block !== 'object') continue
    const text = (block as { readonly text?: unknown }).text
    if (typeof text !== 'string') continue
    const match = TASK_ID_TAG.exec(text)
    if (match?.[1] !== undefined) return match[1]
  }
  return undefined
}

export const labelOf = (labellers: ReadonlySet<MessageLabeller>, row: MessageRow): string | undefined => {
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

export const agentRowLabelOf = (
  labellers: ReadonlySet<AgentRowLabeller>,
  row: AgentRowView,
): AgentRowText | undefined => {
  for (const labeller of labellers) {
    try {
      const text = labeller(row)
      if (text !== undefined && text.label !== '') return text
    } catch {
      // A broken agent-row labeller leaves the engine's native label intact (R40).
    }
  }
  return undefined
}

// Pure ES2022 UTF-8 encoder (no DOM TextEncoder dependency under lib: ["ES2022"]).
export const utf8Bytes = (text: string): Uint8Array => {
  const out: number[] = []
  for (let i = 0; i < text.length; i++) {
    let code = text.charCodeAt(i)
    if (code < 0x80) {
      out.push(code)
    } else if (code < 0x800) {
      out.push(0xc0 | (code >> 6), 0x80 | (code & 0x3f))
    } else if (code >= 0xd800 && code <= 0xdbff && i + 1 < text.length) {
      const low = text.charCodeAt(i + 1)
      if (low >= 0xdc00 && low <= 0xdfff) {
        i++
        code = 0x10000 + (((code - 0xd800) << 10) | (low - 0xdc00))
        out.push(0xf0 | (code >> 18), 0x80 | ((code >> 12) & 0x3f), 0x80 | ((code >> 6) & 0x3f), 0x80 | (code & 0x3f))
      } else {
        out.push(0xef, 0xbf, 0xbd)
      }
    } else if (code >= 0xd800 && code <= 0xdfff) {
      out.push(0xef, 0xbf, 0xbd)
    } else {
      out.push(0xe0 | (code >> 12), 0x80 | ((code >> 6) & 0x3f), 0x80 | (code & 0x3f))
    }
  }
  return new Uint8Array(out)
}

export const shouldDim = (dimmers: ReadonlySet<ToolDimmer>, call: ToolCall): boolean => {
  for (const dimmer of dimmers) {
    try {
      if (dimmer(call)) return true
    } catch {
      // A broken dimmer leaves the engine's native row intact.
    }
  }
  return false
}

export const resultLinesOf = (output: unknown): readonly string[] => {
  let text = ''
  if (typeof output === 'string') {
    text = output
  } else if (isObject(output)) {
    const parts = [str(output['stdout']), str(output['stderr'])].filter(p => p !== '')
    text = parts.join('\n')
  }
  const clean = text.replace(/\n+$/, '')
  return clean === '' ? [] : clean.split('\n')
}

export const tellAll = (listeners: ReadonlySet<(change: PromptChange) => void>, change: PromptChange): void => {
  for (const listener of listeners) {
    try {
      listener(change)
    } catch {
      // A broken listener never interferes with the prompt box.
    }
  }
}

export const rewritten = (rewrites: ReadonlySet<TextRewrite>, text: string): string => {
  let out = text
  for (const rewrite of rewrites) {
    try {
      out = rewrite(out) ?? out
    } catch {
      // A broken rewrite leaves the text as it came.
    }
  }
  return out
}

export const rewrittenAsync = async (rewrites: ReadonlySet<SubmitRewrite>, text: string): Promise<string> => {
  let out = text
  for (const rewrite of rewrites) {
    try {
      out = (await rewrite(out)) ?? out
    } catch {
      // A broken submit rewrite leaves the prompt untouched (R40).
    }
  }
  return out
}

// A tool call's arguments are the event's fields beside the three the engine reserves.
export const callOf = (tools: Tools, e: { readonly tool: string }): ToolCall => {
  const { tool, tool_use_id: _id, agentId: _agent, ...input } = e as Record<string, unknown> & { readonly tool: string }
  return { name: tools.served.get(tool)?.name ?? tool, input }
}

// Applies each rewriter's keys in turn; one that throws or names a reserved key is skipped, so the call still runs.
export const rewrittenCall = async <E extends { readonly tool: string }>(tools: Tools, e: E): Promise<E> => {
  let out = e
  for (const rewrite of tools.rewriters) {
    try {
      const patch = await rewrite(callOf(tools, out))
      if (patch === undefined || 'tool' in patch || 'tool_use_id' in patch || 'agentId' in patch) continue
      out = { ...out, ...patch }
    } catch {
      continue
    }
  }
  return out
}

// Each watcher sees the call and may hand back what to run on its output; a watcher that throws is skipped alone.
type CallEvent = { readonly tool: string; readonly tool_use_id?: string; readonly agentId?: string }

export const watchCall = (tools: Tools, e: CallEvent): ((out: unknown) => void) => {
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

const MAX_DIMMED_CALLS = 512

export const noteDimmed = (tools: Tools, id: string | undefined, call: ToolCall): void => {
  if (id === undefined || id === '' || tools.dimmers.size === 0 || !shouldDim(tools.dimmers, call)) return
  tools.dimmedCalls.delete(id)
  tools.dimmedCalls.set(id, call)
  if (tools.dimmedCalls.size > MAX_DIMMED_CALLS) {
    const oldest = tools.dimmedCalls.keys().next().value
    if (oldest !== undefined) tools.dimmedCalls.delete(oldest)
  }
}

// Pure map copy adding or deleting one mod's entry; `update` must take each atom const directly for static checks.
export function withKey<T>(all: Record<string, T>, key: string, value: T | null): Record<string, T> {
  const next = { ...all }
  if (value === null) delete next[key]
  else next[key] = value
  return next
}

// Fits the picture in the box at its aspect; a terminal cell is about twice as tall as it is wide.
export const fitCells = (picture: Picture, columns: number, rows: number): { columns: number; rows: number } => {
  const clamp = (n: number): number => Math.max(1, Math.min(255, Math.floor(n)))
  const scale = Math.min(clamp(columns) / picture.width, (clamp(rows) * 2) / picture.height)
  return { columns: clamp(picture.width * scale), rows: clamp((picture.height * scale) / 2) }
}

// The lines of the bands `keep` accepts, in key order.
export const bandLinesOf = (
  all: Readonly<Record<string, readonly string[]>>,
  keep: (key: string) => boolean,
): readonly string[] =>
  Object.keys(all)
    .filter(keep)
    .sort()
    .flatMap(key => all[key] ?? [])
