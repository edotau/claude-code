// dispatch-spawn: spawn background dispatches from the host UI and follow them through
// `claude-code agents dispatch --format stream-json`.
//
//   /dispatch [--agent <id>] [--tier <t>] [--ability <a>[=<via>]]... <task>   start one in the background
//   /dispatch list                                                            the ones this session started
//   /dispatch cancel <id>                                                     stop one
//
// Each stdout line is one JSON event carrying `schema`; lines with an unknown schema or no JSON are skipped,
// never guessed at. Progress is shown in the `dispatch-spawn` band and the end is announced with a notice.

import {
  cliBinary,
  disposeAll,
  errorText,
  isObject,
  num,
  parseDocument,
  str,
  type JsonObject,
  type Mod,
  type Result,
  type StreamHandle,
} from '../shared/host'

const EVENT_SCHEMAS = [1] as const
const BAND_KEY = 'dispatch-spawn'
const VALUE_FLAGS: readonly string[] = ['--agent', '--tier', '--ability', '--workdir', '--effort']
const TERMINAL: readonly string[] = ['ok', 'failed', 'canceled', 'lost']

export type SpawnRequest = {
  readonly flags: readonly string[]
  readonly task: string
}

export type Tracked = {
  readonly key: string
  readonly task: string
  readonly handle: StreamHandle
  id: string
  status: string
  agent: string
  model: string
  tokensOut: number
  lastText: string
}

export type DispatchEvent = {
  readonly type: string
  readonly id: string
  readonly status: string
  readonly agent: string
  readonly model: string
  readonly tokensOut: number
  readonly text: string
  readonly error: string
}

// Split `/dispatch` arguments into the forwarded value flags and the task. Only VALUE_FLAGS are forwarded, so
// the task text can never smuggle another CLI flag in.
export const parseSpawn = (args: string): Result<SpawnRequest> => {
  const words = args.trim().split(/\s+/).filter(w => w !== '')
  const flags: string[] = []
  let i = 0
  while (i < words.length) {
    const word = words[i] ?? ''
    if (word === '--') {
      i++
      break
    }
    const eq = word.indexOf('=')
    const name = word.startsWith('--') && eq > 0 ? word.slice(0, eq) : word
    if (!VALUE_FLAGS.includes(name)) break
    if (name !== word) {
      flags.push(name, word.slice(eq + 1))
      i++
      continue
    }
    const value = words[i + 1]
    if (value === undefined) return { ok: false, error: `dispatch: ${word} needs a value` }
    flags.push(word, value)
    i += 2
  }
  const task = words.slice(i).join(' ')
  if (task === '') return { ok: false, error: 'dispatch: no task given' }
  return { ok: true, value: { flags, task } }
}

// One stream line to an event, or null when the line is not a schema-checked JSON object.
export const eventOf = (line: string): DispatchEvent | null => {
  if (line.trim() === '') return null
  const doc = parseDocument(line, EVENT_SCHEMAS)
  if (!doc.ok) return null
  const e: JsonObject = doc.value
  const d = isObject(e['dispatch']) ? e['dispatch'] : {}
  const route = isObject(d['route']) ? d['route'] : {}
  const usage = isObject(d['usage']) ? d['usage'] : {}
  return {
    type: str(e['type']),
    id: str(d['id']) || str(e['id']),
    status: str(d['status']) || str(e['status']),
    agent: str(route['agent']),
    model: str(route['model']),
    tokensOut: num(usage['output_tokens']),
    text: str(e['text']),
    error: str(d['error']) || str(e['error']),
  }
}

const apply = (t: Tracked, e: DispatchEvent): void => {
  if (e.id) t.id = e.id
  if (e.status) t.status = e.status
  if (e.agent) t.agent = e.agent
  if (e.model) t.model = e.model
  if (e.tokensOut > 0) t.tokensOut = e.tokensOut
  if (e.text) t.lastText = e.text.split('\n').filter(l => l.trim() !== '').pop() ?? t.lastText
  if (e.error) t.lastText = e.error
}

const clip = (text: string, max: number): string => (text.length > max ? `${text.slice(0, max - 1)}…` : text)

export const describe = (t: Tracked): string => {
  const who = [t.agent, t.model].filter(p => p !== '').join('/')
  const head = `${t.id || t.key} ${t.status}${who ? ` ${who}` : ''}${t.tokensOut > 0 ? ` ${t.tokensOut} out` : ''}`
  return t.lastText ? `${head} — ${clip(t.lastText, 80)}` : `${head} — ${clip(t.task, 80)}`
}

const dispatchSpawn: Mod = host => {
  const tracked = new Map<string, Tracked>()
  let counter = 0

  const redraw = (): void => {
    const running = [...tracked.values()].filter(t => !TERMINAL.includes(t.status))
    host.ui.setBand(BAND_KEY, running.length > 0 ? running.map(describe) : null)
  }

  const follow = async (t: Tracked): Promise<void> => {
    try {
      for await (const line of t.handle.lines) {
        const e = eventOf(line)
        if (!e) continue
        apply(t, e)
        redraw()
      }
      const end = await t.handle.done
      if (!TERMINAL.includes(t.status)) {
        t.status = end.exitCode === 0 ? 'ok' : 'failed'
        if (end.exitCode !== 0 && end.stderr.trim()) t.lastText = end.stderr.trim().split('\n')[0] ?? t.lastText
      }
    } catch (err) {
      t.status = 'failed'
      t.lastText = errorText(err)
    }
    redraw()
    host.ui.notify(`dispatch ${describe(t)}`)
  }

  const spawn = async (request: SpawnRequest): Promise<Tracked> => {
    const argv = [await cliBinary(host), 'agents', 'dispatch', ...request.flags, '--format', 'stream-json', '--', request.task]
    counter++
    const t: Tracked = {
      key: `local-${counter}`,
      task: request.task,
      handle: host.process.stream(argv),
      id: '',
      status: 'starting',
      agent: '',
      model: '',
      tokensOut: 0,
      lastText: '',
    }
    tracked.set(t.key, t)
    redraw()
    void follow(t)
    return t
  }

  const find = (ref: string): Tracked | undefined =>
    tracked.get(ref) ?? [...tracked.values()].find(t => t.id === ref)

  const command = host.commands.register(
    {
      name: 'dispatch',
      description: 'Start a background dispatch, list or cancel them',
      argumentHint: '[list | cancel <id> | [--agent <id>] [--ability <a>] <task>]',
    },
    async args => {
      const trimmed = args.trim()
      if (trimmed === 'list' || trimmed === '') {
        const all = [...tracked.values()]
        return { text: all.length > 0 ? all.map(describe).join('\n') : 'dispatch: none started in this session' }
      }
      const cancel = /^cancel\s+(\S+)$/.exec(trimmed)
      if (cancel?.[1] !== undefined) {
        const t = find(cancel[1])
        if (!t) return { text: `dispatch: no dispatch ${cancel[1]} started in this session` }
        if (TERMINAL.includes(t.status)) return { text: `dispatch: ${t.id || t.key} already ${t.status}` }
        t.handle.cancel()
        return { text: `dispatch: cancel sent to ${t.id || t.key}` }
      }
      const request = parseSpawn(trimmed)
      if (!request.ok) return { text: request.error }
      try {
        const t = await spawn(request.value)
        return { text: `dispatch: started ${t.key}` }
      } catch (err) {
        return { text: `dispatch: could not start (${errorText(err)})` }
      }
    },
  )

  const cancelAll = {
    dispose(): void {
      for (const t of tracked.values()) if (!TERMINAL.includes(t.status)) t.handle.cancel()
      host.ui.setBand(BAND_KEY, null)
    },
  }

  return disposeAll([command, cancelAll])
}

export default dispatchSpawn
