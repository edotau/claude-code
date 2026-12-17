// Harness tools for Pi and Claude Code mods: each call runs server-side over the shared IPC client.

import { disposeAll, type Disposable, type Host } from './host'
import { isPiExtensionAPI, type ExtensionAPI, type PiToolDefinition, type PiToolResult } from './pi'
import { PI_GOROUTINES_GUIDELINES } from './pi_dag'
import { asError, harnessEnv, recordOf, type HarnessIPCClient, type PiIPCToolResult } from './pi_ipc'

type Input = Readonly<Record<string, unknown>>

/** One harness tool: its model-facing definition, input check and the client timeout in milliseconds. */
export type PiToolSpec = {
  readonly name: string
  readonly label: string
  readonly description: string
  readonly promptSnippet: string
  readonly promptGuidelines?: readonly string[] | undefined
  readonly parameters: Readonly<Record<string, unknown>>
  readonly timeoutMs: number
  readonly check?: ((input: Input) => string | undefined) | undefined
}

/** Tools Pi workers get beside read, grep and find. */
export const PI_SEARCH_TOOLS: readonly string[] = ['glob', 'websearch', 'graph_slice', 'ctx_search']

/** Tools Pi workers get beside bash. */
export const PI_EXEC_TOOLS: readonly string[] = ['run_goroutines', 'ctx_batch', 'verify_changes', 'run_script']

const prop = (type: string, description: string, extra: Readonly<Record<string, unknown>> = {}) => ({
  type,
  description,
  ...extra,
})
const str = (description: string, extra?: Readonly<Record<string, unknown>>) => prop('string', description, extra)
const int = (description: string) => prop('integer', description)
const bool = (description: string) => prop('boolean', description)
const strs = (description: string) => prop('array', description, { items: { type: 'string' } })
const schema = (properties: Readonly<Record<string, unknown>>, required: readonly string[] = []) => ({
  type: 'object',
  ...(required.length > 0 ? { required } : {}),
  properties,
})

const LANGUAGES = { enum: ['bash', 'sh', 'python', 'javascript', 'go'] }

const textOf = (value: unknown): string => (typeof value === 'string' ? value.trim() : '')

const listOf = (value: unknown): string[] =>
  Array.isArray(value) ? value.map(textOf).filter(item => item !== '') : []

const needs = (message: string, ok: boolean): string | undefined => (ok ? undefined : message)

const sliceSchema = schema({
  target: { type: 'string' },
  targets: { type: 'array', items: { type: 'string' } },
  grep: { type: 'string' },
  fixed_strings: { type: 'boolean' },
  limit: { type: 'integer' },
  max_lines: { type: 'integer' },
  context_lines: { type: 'integer' },
  callers: { type: 'integer' },
  no_callers: { type: 'boolean' },
  tests: { type: 'boolean' },
})

/** The output-cap wording both run_goroutines definitions show. */
export const GOROUTINES_OUTPUT_BYTES =
  'Inline bytes shared by all task outputs (default 16384, -1 uncut); the rest is indexed into ctx_search'

/** One run_goroutines task, shared by the Pi and Claude Code tool definitions. */
export const GOROUTINES_TASK_SCHEMA = schema(
  {
    key: str('Unique task key referenced by downstream after lists'),
    after: strs('Upstream task keys to wait for'),
    owns: strs('Write paths; conflicting tasks serialize'),
    reads: strs('Read paths; shared with readers, serialized around writers'),
    locks: strs('Named exclusive mutex keys; tasks sharing a lock serialize'),
    read_only: bool('True when the task makes no file edits'),
    speculate: { type: 'boolean' },
    language: { type: 'string', ...LANGUAGES },
    script: str('Inline script; upstream outputs arrive as JSON in CODEMODE_DEPS'),
    code: { type: 'string' },
    trigger_rule: {
      type: 'string',
      enum: ['none_failed', 'all_success', 'none_failed_min_one_success', 'all_done', 'one_failed', 'one_failed_eager', 'first_success', 'quorum'],
    },
    quorum: { type: 'integer' },
    race_group: { type: 'string' },
    first_k: { type: 'integer' },
    hedge_after_ms: { type: 'integer' },
    dedupe_key: { type: 'string' },
    over: str('Upstream key or key.field array to fan out across; the item is $item or CODEMODE_ITEM'),
    pool: { type: 'string', enum: ['cpu', 'io', 'proc', 'llm'] },
    retries: { type: 'integer' },
    retry_delay_ms: { type: 'integer' },
    call: str('Upstream MCP tool target as <server>.<tool>'),
    args: { type: 'object' },
    slice: sliceSchema,
    read: prop('object', '{path, start_line, end_line, max_bytes}'),
    grep: prop('object', '{pattern, paths, fixed_strings, limit}'),
    glob: prop('object', '{pattern, path, limit}'),
    select: prop('object', '{from, keys, flatten, unique, non_empty} over after outputs'),
    prompt: { type: 'string' },
    system_prompt: { type: 'string' },
    timeout_ms: { type: 'integer' },
  },
  ['key'],
)

const SEARCH_SPECS: readonly PiToolSpec[] = [
  {
    name: 'glob',
    label: 'Glob',
    description:
      'Fast file pattern matching across the repository respecting .gitignore (e.g. "**/*.go", "agents/*.md").',
    promptSnippet: 'Match file paths by glob pattern',
    parameters: schema(
      {
        pattern: str('Glob pattern to match files against'),
        path: str('Optional directory to search within (defaults to cwd)'),
        limit: int('Maximum matching paths to return (default 200)'),
      },
      ['pattern'],
    ),
    timeoutMs: 20_000,
  },
  {
    name: 'websearch',
    label: 'Web Search',
    description: 'Search the web via the harness Tavily/Brave router for documentation, releases, issues, and facts.',
    promptSnippet: 'Search public web pages and documentation',
    parameters: schema(
      {
        query: str('Search query string'),
        include_domain: str('Optional comma-separated domains to restrict results to'),
        exclude_domain: str('Optional comma-separated domains to exclude'),
        max: int('Maximum results (default 5)'),
        answer: bool('Include a synthesized summary when supported'),
      },
      ['query'],
    ),
    timeoutMs: 40_000,
    check: input => needs('websearch: query is required', textOf(input['query']) !== ''),
  },
  {
    name: 'graph_slice',
    label: 'Graph Slice',
    description:
      'Extract complete enclosing Go/Python/TypeScript/Markdown declaration bodies plus direct caller spans in one call.',
    promptSnippet: 'Slice complete symbol or file:line declarations with callers',
    parameters: schema({
      targets: strs('File:line, file#sym, file path, symbol names, or path scopes when grep is set'),
      grep: str('Search pattern whose matching enclosing declarations are sliced in one call'),
      fixed_strings: bool('Treat grep pattern as a literal string'),
      callers: int('Maximum direct callers per symbol (default 5, 0 disables)'),
      no_callers: bool('Omit direct caller spans'),
      max_lines: int('Maximum lines per sliced body (default 160, -1 unbounded)'),
      tests: bool('Include test symbols and test callers'),
    }),
    timeoutMs: 40_000,
    check: input =>
      needs('graph_slice: provide targets or grep', listOf(input['targets']).length > 0 || textOf(input['grep']) !== ''),
  },
  {
    name: 'ctx_search',
    label: 'Context Search',
    description:
      'Search local SQLite external-content FTS5 (Porter BM25 + Trigram RRF) across spilled outputs, logs, files, directories, and URLs.',
    promptSnippet: 'Search off-context FTS5 spilled outputs, logs, and files',
    parameters: schema({
      queries: strs('Search queries matched via Porter BM25 + Trigram RRF'),
      query: str('Single search query shorthand'),
      paths: strs('Files, directories, or URLs to JIT-index and search'),
      path: str('Single target path or URL shorthand'),
      depth: int('Directory scan depth (default 2)'),
      scope: str('Search scope when paths are omitted', { enum: ['worktree', 'session', 'all'] }),
      limit: int('Maximum snippets returned (default 5)'),
      offset: int('Result offset'),
      reverse: bool('Tail-first ordering for logs and traces'),
      delta: bool('Replace unchanged snippets with references in this session; false returns full text'),
    }),
    timeoutMs: 40_000,
    check: input =>
      needs('ctx_search: provide queries or query', listOf(input['queries']).length > 0 || textOf(input['query']) !== ''),
  },
]

/** What run_goroutines does and when to use it, shared by the mod's tool and the Pi tool. */
export const GOROUTINES_DESCRIPTION =
  'Run 2+ independent reads, searches, slices, checks or disjoint-file steps together as goroutines in this single ' +
  'agent, with no subagent. Each task has a key, optional after/owns/reads/locks, and one of read, grep, glob, select, ' +
  'slice, script (upstream outputs in CODEMODE_DEPS), call or prompt. Patterns: race_group+first_k for the first answer, ' +
  'over+select for map-reduce, hedge_after_ms or trigger_rule one_failed_eager for slow tasks, trigger_rule quorum ' +
  'for K-of-N checks, reads/owns RW path leases, named locks mutexes, dedupe_key and pool_limits.'

const EXEC_SPECS: readonly PiToolSpec[] = [
  {
    name: 'run_goroutines',
    label: 'Run Goroutines',
    description: `${GOROUTINES_DESCRIPTION} detach/await_id runs slow checks in the background.`,
    promptSnippet: 'Run steps as goroutines (race, hedge, map-reduce, quorum, read/grep/glob/select)',
    promptGuidelines: PI_GOROUTINES_GUIDELINES,
    parameters: schema({
      description: str("Short label for the run (3-5 words), shown in the run's status line"),
      concurrency: int('Max concurrent goroutines (default 8)'),
      max_concurrency: int('Optional adaptive concurrency ceiling'),
      pool_limits: { type: 'object', description: 'Optional per-pool concurrency caps (cpu, io, proc, llm)' },
      policy: str('Failure policy', { enum: ['all', 'fail_fast', 'best_effort'] }),
      timeout_ms: int('Overall wall-clock timeout in ms'),
      max_output_bytes: int(GOROUTINES_OUTPUT_BYTES),
      detach: bool('Run in background and return future_id immediately'),
      await_id: str('Await a previously detached future_id'),
      tasks: { type: 'array', items: GOROUTINES_TASK_SCHEMA },
    }),
    timeoutMs: 620_000,
    check: input =>
      needs(
        'run_goroutines: provide tasks or await_id',
        (Array.isArray(input['tasks']) && input['tasks'].length > 0) || textOf(input['await_id']) !== '',
      ),
  },
  {
    name: 'ctx_batch',
    label: 'Context Batch',
    description:
      'Run multiple shell commands concurrently, index combined output into ctx_search, and return RRF-filtered snippets or a compact preview.',
    promptSnippet: 'Run shell commands concurrently and index output into ctx_search',
    parameters: schema(
      {
        commands: strs('Shell commands to run concurrently and index'),
        queries: strs('Optional RRF queries to filter combined output'),
        serial: bool('Run commands sequentially instead of in parallel'),
        limit: int('Max matched chunks when queries are provided'),
      },
      ['commands'],
    ),
    timeoutMs: 130_000,
    check: input => needs('ctx_batch: provide commands', listOf(input['commands']).length > 0),
  },
  {
    name: 'verify_changes',
    label: 'Verify Changes',
    description: 'Run touched-scope gofmt, build, vet, graph check, caps, markdown, mods, and optional tests concurrently.',
    promptSnippet: 'Run parallel touched-scope readiness verification',
    parameters: schema({
      paths: strs('Optional repo paths instead of git diff'),
      base: str('Base git ref for touched discovery (default main)'),
      all: bool('Check entire repo instead of touched files'),
      test: bool('Also run go test -race on touched packages'),
    }),
    timeoutMs: 190_000,
  },
  {
    name: 'run_script',
    label: 'Run Script',
    description:
      'Run a bash, sh, python, javascript, or go script through the harness with raw output (no rtk rewrite). Pass read_only: true for inspection scripts.',
    promptSnippet: 'Run a multi-language script with raw output',
    parameters: schema(
      {
        language: str('Interpreter for the script (default bash)', LANGUAGES),
        script: str('Script source'),
        read_only: bool('True when the script makes no file edits (skips post-run format/lint scan)'),
        timeout_ms: int('Wall-clock limit in ms'),
      },
      ['script'],
    ),
    timeoutMs: 620_000,
    check: input => needs('run_script: script is empty', textOf(input['script']) !== ''),
  },
]

/** Every harness tool in registration order. */
export const PI_TOOL_SPECS: readonly PiToolSpec[] = [...SEARCH_SPECS, ...EXEC_SPECS]

/** Every harness tool name. */
export const PI_TOOL_NAMES: readonly string[] = PI_TOOL_SPECS.map(spec => spec.name)

/** Runs one tool through the IPC client; a failed call returns its message as an error result, never a throw. */
export const runPiTool = async (
  client: HarnessIPCClient,
  spec: PiToolSpec,
  input: unknown,
  cwd?: string,
): Promise<PiIPCToolResult> => {
  const params = recordOf(input)
  const refusal = spec.check?.(params)
  if (refusal !== undefined) return { text: refusal, isError: true }
  try {
    return await client.tool(spec.name, params, spec.timeoutMs, cwd, harnessEnv()['CLAUDE_CODE_DISPATCH_ID']?.trim())
  } catch (error) {
    return { text: `${spec.name}: ${asError(error).message}`, isError: true }
  }
}

/** The Pi tool definition for one spec, executing through the IPC client. */
export const piToolDefinition = (spec: PiToolSpec, client: HarnessIPCClient): PiToolDefinition => ({
  name: spec.name,
  label: spec.label,
  description: spec.description,
  promptSnippet: spec.promptSnippet,
  ...(spec.promptGuidelines !== undefined ? { promptGuidelines: spec.promptGuidelines } : {}),
  parameters: spec.parameters,
  async execute(_id, params, _signal, _onUpdate, ctx): Promise<PiToolResult> {
    const ran = await runPiTool(client, spec, params, ctx?.cwd)
    return { content: [{ type: 'text', text: ran.text }], ...(ran.isError ? { isError: true } : {}) }
  },
})

/** Registers the eight harness tools with a Claude Code Host or a Pi ExtensionAPI over one IPC client. */
export function installPiTools(host: Host, client: HarnessIPCClient): Disposable
export function installPiTools(pi: ExtensionAPI, client: HarnessIPCClient): void
export function installPiTools(
  target: Host | ExtensionAPI,
  client: HarnessIPCClient,
): Disposable | void {
  if (isPiExtensionAPI(target)) {
    for (const spec of PI_TOOL_SPECS) target.registerTool(piToolDefinition(spec, client))
    return
  }
  const handles = PI_TOOL_SPECS.map(spec =>
    target.tools.register(
      { name: spec.name, description: spec.description, inputSchema: spec.parameters },
      async input => ({ text: (await runPiTool(client, spec, input)).text }),
    ),
  )
  return disposeAll(handles)
}
