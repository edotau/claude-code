// Pure helpers for dual-mode (`native` | `legacy` | `off`) subagent AgentRow formatting and
// `.runtime/agent-names/` receipt persistence consumed by `bin/.hookd --subagent-statusline`.

import { isObject, num, str, utf8Bytes, type Host, type JsonObject, type Result } from '../shared/host'

export type SubagentRowMode = 'native' | 'legacy' | 'off'

export type TierDefaults = {
  readonly hostModel: string
  readonly haiku: string
  readonly sonnet: string
  readonly opus: string
}

// Thin forwarding wrappers run their outer Bash shell on haiku; never surface that shell model as their target model.
export const THIN_WRAPPERS: ReadonlySet<string> = new Set(['codex', 'copilot', 'gemini', 'opencode'])

const RECEIPT_STALE_MS = 24 * 60 * 60 * 1000
const MODE_RECEIPT_STALE_MS = 7 * 24 * 60 * 60 * 1000

const squashSpaces = (text: string): string => text.replace(/\s+/g, ' ').trim()

export const parseRowMode = (raw: string | undefined): SubagentRowMode | null => {
  switch ((raw ?? '').trim().toLowerCase()) {
    case 'native':
    case 'inline':
      return 'native'
    case 'legacy':
    case 'child':
      return 'legacy'
    case 'off':
    case 'stock':
      return 'off'
    default:
      return null
  }
}

export const stripContextTag = (model: string): string => model.trim().replace(/\[1m\]$/i, '')

export const resolveTierModel = (raw: string, defaults: TierDefaults): string => {
  const clean = stripContextTag(raw)
  switch (clean.toLowerCase()) {
    case '':
      return ''
    case 'haiku':
      return stripContextTag(defaults.haiku) || clean
    case 'sonnet':
      return stripContextTag(defaults.sonnet) || clean
    case 'opus':
      return stripContextTag(defaults.opus) || clean
    case 'inherit':
      return stripContextTag(defaults.hostModel)
    default:
      return clean
  }
}

const stripLeadingToken = (body: string, lead: string): string | null => {
  if (lead === '' || body.length < lead.length) return null
  if (body.slice(0, lead.length).toLowerCase() !== lead.toLowerCase()) return null
  const rest = body.slice(lead.length)
  if (rest === '') return ''
  if (rest.startsWith(':')) return rest.slice(1).trim()
  if (rest.startsWith(' ')) return rest.trim()
  return null
}

// Formats Claude's native `AgentRow` `props.label` as `<model>: <activity>` without duplicating leading prefixes.
export const formatNativeAgentLabel = (
  model: string,
  agentType: string,
  rawLabel: string,
  fallbackDesc: string,
): string => {
  const cleanModel = stripContextTag(model)
  if (cleanModel === '') return ''
  let body = squashSpaces(rawLabel) || squashSpaces(fallbackDesc)
  if (body !== '') {
    const leads = [cleanModel]
    const low = cleanModel.toLowerCase()
    if (low.startsWith('databricks-')) leads.push(cleanModel.slice('databricks-'.length))
    else if (low.startsWith('system.ai.')) leads.push(cleanModel.slice('system.ai.'.length))
    const cleanType = agentType.trim()
    if (cleanType !== '') leads.push(cleanType)
    for (const lead of leads) {
      const stripped = stripLeadingToken(body, lead)
      if (stripped !== null) {
        body = stripped
        break
      }
    }
  }
  return body === '' ? cleanModel : `${cleanModel}: ${body}`
}

// Agent-type column width: one tab stop past the longest roster name (`opencode`), so every row's model lines up.
const TYPE_COLUMN = 10

// One agent row drawn whole: `<type>` padded to a tab stop, `<model>: <activity>`, then tokens and age.
export const formatAgentRowBody = (
  agentType: string,
  label: string,
  tokens: number,
  startedAt: number,
  now: number,
): string => {
  const type = agentType.trim() || '?'
  const parts = [`${type.padEnd(Math.max(TYPE_COLUMN, type.length + 1))}${label}`]
  if (tokens > 0) parts.push(`${tokens.toLocaleString('en-US')} tokens`)
  const age = startedAt > 0 ? formatAge(now - startedAt) : ''
  if (age !== '') parts.push(age)
  return parts.join(' · ')
}

export const receiptDirOf = (host: Host): string => {
  const root = host.files.pluginRoot().replace(/\/+$/, '')
  return root === '' ? '' : `${root}/.runtime/agent-names`
}

export const writeModeReceipt = (host: Host, sessionId: string, mode: SubagentRowMode): void => {
  const dir = receiptDirOf(host)
  if (dir === '' || sessionId === '') return
  const file = `${dir}/mode-${encodeURIComponent(sessionId)}.json`
  void host.files.write(file, utf8Bytes(JSON.stringify({ session_id: sessionId, mode }))).catch(() => undefined)
}

export const writeAgentReceipt = (
  host: Host,
  sessionId: string,
  agentId: string,
  agentType: string,
  model: string,
  description: string,
): void => {
  const dir = receiptDirOf(host)
  if (dir === '' || sessionId === '' || agentId === '' || model === '') return
  const doc = {
    session_id: sessionId,
    agent_id: agentId,
    agent_type: agentType,
    model,
    description: squashSpaces(description),
  }
  const file = `${dir}/agent-${encodeURIComponent(agentId)}.json`
  void host.files.write(file, utf8Bytes(JSON.stringify(doc))).catch(() => undefined)
}

export const sweepAgentReceipts = async (host: Host, keepSessionId = ''): Promise<void> => {
  const dir = receiptDirOf(host)
  if (dir === '') return
  const now = Date.now()
  const agentCutoff = now - RECEIPT_STALE_MS
  const modeCutoff = now - MODE_RECEIPT_STALE_MS
  const keepMode = keepSessionId !== '' ? `mode-${encodeURIComponent(keepSessionId)}.json` : ''
  const entries = await host.files.list(dir).catch(() => [])
  for (const f of entries) {
    if (f.kind !== 'file' || !f.name.endsWith('.json')) continue
    if (f.name.startsWith('agent-') && f.mtimeMs < agentCutoff) {
      await host.files.remove(`${dir}/${f.name}`).catch(() => undefined)
    } else if (f.name.startsWith('mode-') && f.name !== keepMode && f.mtimeMs < modeCutoff) {
      await host.files.remove(`${dir}/${f.name}`).catch(() => undefined)
    }
  }
}

const MAX_DRAWER_LINES = 6
const VALUE_FLAGS: readonly string[] = [
  '--agent',
  '--agent-type',
  '--role',
  '--tier',
  '--ability',
  '--workdir',
  '--effort',
  '--model',
  '--provider',
  '--profile',
  '--pool',
  '--runner',
]

export type SpawnRequest = { readonly flags: readonly string[]; readonly task: string }

export type TailBuffer = {
  lines: string[]
  partialText: string
  tokens: number
}

const clipLine = (text: string, max: number): string => (text.length > max ? `${text.slice(0, max - 1)}…` : text)
const DISPATCH_ID = /\b\d{8}T\d{6}\.\d{3}-[a-z0-9]+\b/g
export const idsIn = (text: string): readonly string[] => [...new Set(text.match(DISPATCH_ID) ?? [])]
export const readFailure = (reason: string): string => `dispatch: could not read the tree: ${clipLine(reason, 120)}`

export const formatAge = (ms: number): string => {
  if (ms <= 0) return ''
  const s = Math.floor(ms / 1000)
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  return m < 60 ? `${m}m${String(s % 60).padStart(2, '0')}s` : `${Math.floor(m / 60)}h${String(m % 60).padStart(2, '0')}m`
}

// Split `/dispatch` arguments into allowlisted value flags and task text so the task cannot smuggle CLI flags.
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
  return task === '' ? { ok: false, error: 'dispatch: no task given' } : { ok: true, value: { flags, task } }
}

export const newTailBuffer = (): TailBuffer => ({ lines: [], partialText: '', tokens: 0 })

const pushTailLine = (buf: TailBuffer, raw: string): void => {
  const clean = clipLine(squashSpaces(raw), 180)
  if (clean === '') return
  buf.lines.push(clean)
  if (buf.lines.length > MAX_DRAWER_LINES * 2) {
    buf.lines.splice(0, buf.lines.length - MAX_DRAWER_LINES * 2)
  }
}

const flushPartialTail = (buf: TailBuffer): void => {
  if (buf.partialText === '') return
  pushTailLine(buf, buf.partialText)
  buf.partialText = ''
}

export const ingestTailDoc = (buf: TailBuffer, doc: JsonObject): boolean => {
  const kind = str(doc['kind'])
  const text = str(doc['text'])
  if (kind === 'usage') {
    const u = isObject(doc['usage']) ? doc['usage'] : {}
    const total = num(u['input_tokens']) + num(u['output_tokens'])
    if (total > 0 && total !== buf.tokens) {
      buf.tokens = total
      return true
    }
    return false
  }
  if (kind === 'text') {
    if (text === '') return false
    const joined = buf.partialText + text
    const parts = joined.split('\n')
    buf.partialText = parts.pop() ?? ''
    for (const part of parts) pushTailLine(buf, part)
    return true
  }
  if (kind === 'thinking') {
    const clean = clipLine(squashSpaces(text), 160)
    if (clean === '') return false
    flushPartialTail(buf)
    const entry = `[thinking] ${clean}`
    const lastIdx = buf.lines.length - 1
    if (lastIdx >= 0 && (buf.lines[lastIdx] ?? '').startsWith('[thinking] ')) buf.lines[lastIdx] = entry
    else pushTailLine(buf, entry)
    return true
  }
  if (kind === 'tool_use') {
    flushPartialTail(buf)
    const detailText = squashSpaces(`${str(doc['tool_name'])} ${text}`)
    pushTailLine(buf, detailText !== '' ? `[tool] ${detailText}` : '[tool]')
    return true
  }
  if (kind === 'error') {
    flushPartialTail(buf)
    if (text !== '') pushTailLine(buf, `[error] ${text}`)
    return true
  }
  if (kind === 'done') {
    flushPartialTail(buf)
    const res = isObject(doc['result']) ? doc['result'] : {}
    const doneStatus = str(res['status']) || text || 'done'
    pushTailLine(buf, `[done] ${doneStatus}`)
    return true
  }
  return false
}

export const visibleTailLines = (buf: TailBuffer): readonly string[] => {
  const tail = squashSpaces(buf.partialText)
  const all = tail !== '' ? [...buf.lines, clipLine(tail, 180)] : buf.lines
  return all.slice(-MAX_DRAWER_LINES)
}
