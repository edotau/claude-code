// codemode: the harness implementation of the `code_mode` and `code_only` abilities, loaded into `runner: pi`.
//
// The ability arrives the same way the PATH shim reads it, through CODEMODE:
//   CODEMODE=on    code_mode  — the model gains a `run_script` tool beside its usual tools
//   CODEMODE=only  code_only  — every other tool call is refused; all work goes through `run_script`
// Any other value (or none) leaves the mod inert apart from `/codemode`.
//
// `run_script` does not execute anything itself. It writes one typed request to
// `claude-code agents codemode --exec --format json` on stdin and reads one typed result from stdout, so the
// harness owns the sandbox, the shell decision (raw output, no rtk rewrite) and the record of what ran.

import {
  disposeAll,
  errorText,
  isObject,
  num,
  runDocument,
  str,
  bool,
  type Disposable,
  type Host,
  type JsonObject,
  type Mod,
  type Result,
  type ToolCall,
  type ToolVerdict,
} from '../shared/host'

const REQUEST_SCHEMA = 1
const RESULT_SCHEMAS = [1] as const
const TOOL_NAME = 'run_script'
const DEFAULT_SCRIPT_TIMEOUT_MS = 120_000
const MAX_SCRIPT_TIMEOUT_MS = 600_000

export type Ability = 'code_mode' | 'code_only'
export type Language = 'bash' | 'sh' | 'python' | 'javascript' | 'go'

const LANGUAGES: readonly Language[] = ['bash', 'sh', 'python', 'javascript', 'go']

// Same spellings as shellwrap.CodeModeOn: on, 1 and true mean code_mode; only means code_only.
export const abilityOf = (value: string | undefined): Ability | null => {
  switch ((value ?? '').trim().toLowerCase()) {
    case 'only':
      return 'code_only'
    case 'on':
    case '1':
    case 'true':
      return 'code_mode'
    default:
      return null
  }
}

export type ScriptRequest = {
  readonly schema: typeof REQUEST_SCHEMA
  readonly ability: Ability
  readonly session: string
  readonly language: Language
  readonly script: string
  readonly timeout_ms: number
}

export type ScriptResult = {
  readonly exitCode: number
  readonly stdout: string
  readonly stderr: string
  readonly truncated: boolean
  readonly durationMs: number
  readonly formatted: readonly string[]
  readonly lint: readonly string[]
}

export const TOOL_SCHEMA: Readonly<Record<string, unknown>> = {
  type: 'object',
  additionalProperties: false,
  required: ['script'],
  properties: {
    language: { type: 'string', enum: LANGUAGES, default: 'bash', description: 'Interpreter for the script' },
    script: { type: 'string', description: 'Script source; call tools as ordinary commands and print what you need' },
    timeout_ms: { type: 'integer', minimum: 1, maximum: MAX_SCRIPT_TIMEOUT_MS, description: 'Wall-clock limit' },
  },
}

// Validate the model's tool input into a request; anything off-schema is refused with a reason it can act on.
export const requestOf = (input: unknown, ability: Ability, session: string): Result<ScriptRequest> => {
  if (!isObject(input)) return { ok: false, error: `${TOOL_NAME}: input must be an object` }
  const script = str(input['script'])
  if (script.trim() === '') return { ok: false, error: `${TOOL_NAME}: script is empty` }
  const language = str(input['language'], 'bash')
  if (!(LANGUAGES as readonly string[]).includes(language)) {
    return { ok: false, error: `${TOOL_NAME}: language must be one of ${LANGUAGES.join(', ')}` }
  }
  const asked = num(input['timeout_ms'], DEFAULT_SCRIPT_TIMEOUT_MS)
  const timeout = Math.min(Math.max(1, Math.floor(asked)), MAX_SCRIPT_TIMEOUT_MS)
  return {
    ok: true,
    value: { schema: REQUEST_SCHEMA, ability, session, language: language as Language, script, timeout_ms: timeout },
  }
}

const strList = (v: unknown): readonly string[] =>
  Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string' && x.length > 0) : []

export const resultOf = (doc: JsonObject): ScriptResult => ({
  exitCode: num(doc['exit_code'], -1),
  stdout: str(doc['stdout']),
  stderr: str(doc['stderr']),
  truncated: bool(doc['truncated']),
  durationMs: num(doc['duration_ms']),
  formatted: strList(doc['formatted']),
  lint: strList(doc['lint']),
})

export const formatResult = (r: ScriptResult): string => {
  const parts: string[] = []
  if (r.stdout) parts.push(r.stdout.trimEnd())
  if (r.stderr) parts.push(`[stderr]\n${r.stderr.trimEnd()}`)
  if (r.formatted.length > 0) parts.push(`[formatted] ${r.formatted.join(', ')}`)
  if (r.lint.length > 0) parts.push(`[lint]\n${r.lint.join('\n')}`)
  const tail = [`exit ${r.exitCode}`]
  if (r.durationMs > 0) tail.push(`${r.durationMs}ms`)
  if (r.truncated) tail.push('output truncated')
  parts.push(`[${tail.join(', ')}]`)
  return parts.join('\n')
}

export const execute = async (host: Host, request: ScriptRequest): Promise<Result<ScriptResult>> => {
  // The CLI enforces the script limit; the outer limit only stops a hung CLI.
  const doc = await runDocument(host, ['agents', 'codemode', '--exec', '--format', 'json'], RESULT_SCHEMAS, {
    stdin: JSON.stringify(request),
    timeoutMs: request.timeout_ms + 10_000,
  })
  return doc.ok ? { ok: true, value: resultOf(doc.value) } : doc
}

// code_only lets exactly one tool through; code_mode never refuses.
export const verdictFor = (ability: Ability, call: ToolCall): ToolVerdict =>
  ability === 'code_mode' || call.name === TOOL_NAME
    ? { allow: true }
    : { allow: false, reason: `code_only: call ${call.name} from a ${TOOL_NAME} script instead` }

const describeMode = (ability: Ability | null): string =>
  ability === null
    ? 'codemode: off (CODEMODE unset)'
    : ability === 'code_only'
      ? `codemode: code_only — every tool goes through ${TOOL_NAME}`
      : `codemode: code_mode — ${TOOL_NAME} is available beside the usual tools`

const codemode: Mod = async host => {
  const ability = abilityOf(await host.env.get('CODEMODE'))
  const owned: Disposable[] = [
    host.commands.register(
      { name: 'codemode', description: 'Show the code-mode ability for this session' },
      async () => ({ text: describeMode(ability) }),
    ),
  ]
  if (ability === null) return disposeAll(owned)

  const tool = host.tools.register(
    {
      name: TOOL_NAME,
      description:
        'Run a bash, sh, python, javascript, or go script through the harness with raw output (no rtk rewrite). ' +
        'Batch several tool calls in one script and print only what you need.',
      inputSchema: TOOL_SCHEMA,
    },
    async input => {
      const request = requestOf(input, ability, await host.session.id())
      if (!request.ok) return { text: request.error }
      try {
        const result = await execute(host, request.value)
        return { text: result.ok ? formatResult(result.value) : `${TOOL_NAME}: ${result.error}` }
      } catch (err) {
        return { text: `${TOOL_NAME}: ${errorText(err)}` }
      }
    },
  )
  owned.push(tool)
  // code_only without its tool would refuse every call with nowhere to send it: the interceptor needs the tool.
  if (ability === 'code_only' && (await tool.registered)) {
    owned.push(host.tools.intercept(call => verdictFor(ability, call)))
  }
  return disposeAll(owned)
}

export default codemode
