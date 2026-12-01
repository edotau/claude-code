// Shared by the mod (no Node), the Ink TUI and node:test: types and pure helpers only, no runtime imports.

import type { History, HistoryMessage, PeerInfo, ChatSummary, Roster } from '../types'

export type { Attachment, ChatSummary, History, HistoryMessage, PeerInfo, Roster } from '../types'

export type RunResult = { exitCode: number; stdout: string; stderr: string }
export type Run = (argv: readonly string[], stdin?: string) => Promise<RunResult>

export const ALL = '#all'
export const HISTORY = 40
const CAP = 2000

// OSC and CSI sequences, then other two-byte escapes; control, C1 and bidi override characters are dropped after.
const ESCAPES = /\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)?|\u001b\[[0-?]*[ -/]*[@-~]?|\u001b[@-Z\\-_]?/g
const CONTROLS = /[\u0000-\u001f\u007f-\u009f‪-‮⁦-⁩]/g

// plain makes untrusted message text safe to draw: no escapes or controls, one line, capped.
export const plain = (v: unknown, max = CAP): string => {
  if (typeof v !== 'string') return ''
  const s = v.replace(ESCAPES, '').replace(/\s+/g, ' ').replace(CONTROLS, '').trim()

  return s.length <= max ? s : Array.from(s).slice(0, max).join('')
}

export const clip = (s: string, width: number): string => {
  const chars = Array.from(s)

  return chars.length > width ? `${chars.slice(0, Math.max(0, width - 1)).join('')}…` : s
}

const num = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) ? v : 0)
const list = (v: unknown): unknown[] => (Array.isArray(v) ? v : [])
const names = (v: unknown): string[] => list(v).map(x => plain(x, 80)).filter(x => x !== '')
const record = (v: unknown): Record<string, unknown> => (typeof v === 'object' && v !== null ? (v as Record<string, unknown>) : {})

const json = (stdout: string): Record<string, unknown> | null => {
  try {
    const v: unknown = JSON.parse(stdout)

    return typeof v === 'object' && v !== null && !Array.isArray(v) ? (v as Record<string, unknown>) : null
  } catch {
    return null
  }
}

// A chat is addressed '#room' or '@peer'; anything else is not sendable and is dropped at the parse.
export const isChat = (s: string): boolean => /^[#@][\w.-]{1,64}$/.test(s)

const chatOf = (v: unknown): ChatSummary | null => {
  const o = record(v)
  const chat = plain(o.chat, 80)
  if (!isChat(chat)) return null
  const members = names(o.members)

  return {
    chat,
    kind: o.kind === 'dm' || (o.kind !== 'room' && chat.startsWith('@')) ? 'dm' : 'room',
    unread: num(o.unread),
    total: num(o.total),
    ...(members.length ? { members } : {}),
    last_seq: num(o.last_seq),
    last_ts: num(o.last_ts),
    last_from: plain(o.last_from, 80),
    last_text: plain(o.last_text, 200),
  }
}

const peerOf = (v: unknown): PeerInfo | null => {
  const o = record(v)
  const name = plain(o.name, 80)
  if (name === '') return null
  const opt = (k: 'status' | 'room' | 'model' | 'cwd' | 'dispatch_id') => (plain(o[k], 200) ? { [k]: plain(o[k], 200) } : {})

  return {
    name,
    kind: o.kind === 'vendor' ? 'vendor' : 'claude',
    online: o.online === true,
    ...opt('status'),
    ...opt('room'),
    ...opt('model'),
    ...opt('cwd'),
    ...opt('dispatch_id'),
    ...(num(o.pid) > 0 ? { pid: num(o.pid) } : {}),
  }
}

// parseRoster reads `agents msg --roster --format json`; null when the output is not that object.
export const parseRoster = (stdout: string): Roster | null => {
  const o = json(stdout)
  if (o === null) return null
  const keep = <T>(v: unknown, of: (x: unknown) => T | null): T[] => list(v).map(of).filter((x): x is T => x !== null)

  return { self: plain(o.self, 80), chats: keep(o.chats, chatOf), peers: keep(o.peers, peerOf) }
}

const messageOf = (v: unknown): HistoryMessage | null => {
  const o = record(v)
  const from = plain(o.from, 80)
  if (from === '') return null
  const files = list(o.files).map(f => ({ path: plain(record(f).path, 400), copy: plain(record(f).copy, 400) })).filter(f => f.path !== '')
  const readBy = names(o.read_by)

  return {
    schema: num(o.schema),
    seq: num(o.seq),
    ts: num(o.ts),
    from,
    text: plain(o.text),
    ...(files.length ? { files } : {}),
    ...(readBy.length ? { read_by: readBy } : {}),
    ...(o.unread === true ? { unread: true } : {}),
  }
}

// parseHistory reads `agents msg <chat> --history N --format json`, oldest message first.
export const parseHistory = (stdout: string): History | null => {
  const o = json(stdout)
  if (o === null) return null
  const members = names(o.members)
  const messages = list(o.messages).map(messageOf).filter((m): m is HistoryMessage => m !== null)

  return {
    chat: plain(o.chat, 80),
    self: plain(o.self, 80),
    ...(members.length ? { members } : {}),
    messages: [...messages].sort((a, b) => a.seq - b.seq || a.ts - b.ts),
  }
}

// mentions lists the distinct @names in a text, in order; an address inside a word (a@b) is not one.
export const mentions = (text: string): string[] => [...new Set(Array.from(text.matchAll(/(?:^|[^\w@])@([\w.-]*\w)/g), m => m[1]!))]

// mentionHint completes the @word being typed at the end of the draft against the peer names.
export const mentionHint = (draft: string, peers: readonly PeerInfo[], max = 5): string[] => {
  const m = /(?:^|\s)@([\w.-]*)$/.exec(draft)
  if (m === null) return []
  const typed = m[1]!.toLowerCase()

  return peers.filter(p => p.name.toLowerCase().startsWith(typed)).sort((a, b) => Number(b.online) - Number(a.online)).slice(0, max).map(p => `@${p.name}`)
}

// A store timestamp is seconds or milliseconds; anything under 1e11 is read as seconds.
export const toMs = (ts: number): number => (ts > 0 && ts < 1e11 ? ts * 1000 : ts)

export const relTime = (ts: number, nowMs: number): string => {
  if (ts <= 0) return ''
  const s = Math.max(0, Math.floor((nowMs - toMs(ts)) / 1000))
  if (s < 5) return 'now'
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.floor(s / 60)}m`

  return s < 86400 ? `${Math.floor(s / 3600)}h` : `${Math.floor(s / 86400)}d`
}

export const clockTime = (ts: number): string => {
  if (ts <= 0) return '--:--'
  const d = new Date(toMs(ts))

  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

const isAll = (chat: string): boolean => chat === ALL || chat === '@all'

// allChat is the roster's everyone-chat under whichever sigil the store uses, else '#all'.
export const allChat = (roster: Roster | null): string => roster?.chats.find(c => isAll(c.chat))?.chat ?? ALL

// sortChats orders the switcher: the everyone-chat, then rooms, then DMs; unread first, then newest, then name.
export const sortChats = (chats: readonly ChatSummary[]): ChatSummary[] => {
  const rank = (c: ChatSummary): number => (isAll(c.chat) ? 0 : c.kind === 'room' ? 1 : 2)

  return [...chats].sort((a, b) =>
    rank(a) - rank(b) || Number(b.unread > 0) - Number(a.unread > 0) || b.last_ts - a.last_ts || a.chat.localeCompare(b.chat))
}

export const totalUnread = (roster: Roster | null): number => (roster ? roster.chats.reduce((n, c) => n + c.unread, 0) : 0)

export const onlinePeers = (roster: Roster | null): PeerInfo[] =>
  (roster ? roster.peers.filter(p => p.online && p.name !== roster.self) : []).sort((a, b) => a.name.localeCompare(b.name))

export const answeringPeers = (roster: Roster | null, chat: string): PeerInfo[] =>
  (roster ? roster.peers.filter(p => p.status === 'answering' && p.room === chat) : []).sort((a, b) => a.name.localeCompare(b.name))

export type Family = 'claude' | 'codex' | 'gemini' | 'copilot' | 'opencode' | 'pi' | 'owner' | 'other'

// familyOf maps a sender name to its agent family; a name outside the known CLIs is 'other'.
export const familyOf = (name: string): Family => {
  const n = name.replace(/^@/, '').toLowerCase()
  if (n === 'owner' || n === 'user' || n === 'human') return 'owner'
  if (/^(gemini|agy)\b/.test(n)) return 'gemini'
  const m = /^(claude|codex|copilot|opencode|pi)\b/.exec(n)

  return m ? (m[1] as Family) : 'other'
}

export const FAMILY_COLOR: Record<Family, string | undefined> = {
  claude: 'cyan', codex: 'green', gemini: 'blue', copilot: 'magenta', opencode: 'yellow', pi: 'white', owner: undefined, other: undefined,
}

// receipt marks a post of your own: sent, or read by every other member (by anyone, when members are unknown).
export const receipt = (m: HistoryMessage, self: string, members?: readonly string[]): string => {
  if (self === '' || m.from !== self) return ''
  const readers = (m.read_by ?? []).filter(r => r !== self)
  const others = (members ?? []).filter(r => r !== self)
  const isRead = others.length ? others.every(o => readers.includes(o)) : readers.length > 0

  return isRead ? '✓✓' : '✓'
}

export const fileName = (path: string): string => path.split('/').filter(Boolean).pop() ?? path

export type Command =
  | { kind: 'send'; chat: string; text: string }
  | { kind: 'switch'; chat: string }
  | { kind: 'attach'; path: string }
  | { kind: 'error'; message: string }
  | { kind: 'none' }

const target = (arg: string, sigil: '#' | '@'): Command => {
  const [first = '', ...rest] = arg.split(/\s+/)
  const chat = `${sigil}${first.replace(/^[#@]/, '')}`
  if (!isChat(chat)) return { kind: 'error', message: sigil === '#' ? 'usage: /room #name [message]' : 'usage: /dm @name [message]' }
  const text = rest.join(' ').trim()

  return text ? { kind: 'send', chat, text } : { kind: 'switch', chat }
}

// parseCommand reads one composer line: a /command, else a message to the active chat.
export const parseCommand = (input: string, active: string, all = ALL): Command => {
  const line = input.trim()
  if (line === '') return { kind: 'none' }
  const m = /^\/(room|dm|all|attach)(?:\s+([\s\S]*))?$/.exec(line)
  if (m === null) return { kind: 'send', chat: active, text: line }
  const arg = (m[2] ?? '').trim()
  if (m[1] === 'room') return target(arg, '#')
  if (m[1] === 'dm') return target(arg, '@')
  if (m[1] === 'all') return arg ? { kind: 'send', chat: all, text: arg } : { kind: 'switch', chat: all }

  return arg ? { kind: 'attach', path: arg } : { kind: 'error', message: 'usage: /attach <path>' }
}

export type Outgoing = { chat: string; text: string; files: string[] }
export type Step = { chat: string; files: string[]; note: string; send?: Outgoing }

// step applies one composer command to the active chat and the held attachments; `send` is what to post, if anything.
export const step = (cmd: Command, chat: string, files: readonly string[]): Step => {
  const held = [...files]
  if (cmd.kind === 'error') return { chat, files: held, note: cmd.message }
  if (cmd.kind === 'attach') return { chat, files: [...held, cmd.path], note: `attached ${plain(fileName(cmd.path), 60)}; Enter sends it` }
  if (cmd.kind === 'switch') return { chat: cmd.chat, files: held, note: '' }
  if (cmd.kind === 'send') return { chat: cmd.chat, files: [], note: '', send: { chat: cmd.chat, text: cmd.text, files: held } }

  return held.length ? { chat, files: [], note: '', send: { chat, text: '', files: held } } : { chat, files: held, note: '' }
}

export const expandHome = (path: string, home: string): string => (home && (path === '~' || path.startsWith('~/')) ? `${home}${path.slice(1)}` : path)

// wrap breaks a line at spaces to fit `width` cells; a longer word is cut.
export const wrap = (text: string, width: number): string[] => {
  const w = Math.max(1, width)
  const out: string[] = []
  let cur = ''
  for (const word of text.split(' ')) {
    let rest = word
    if (cur !== '' && cur.length + 1 + rest.length <= w) {
      cur += ` ${rest}`
      continue
    }
    if (cur !== '') out.push(cur)
    for (; rest.length > w; rest = rest.slice(w)) out.push(rest.slice(0, w))
    cur = rest
  }

  return cur !== '' || out.length === 0 ? [...out, cur] : out
}

const BIN = 'claude-code'
const fromFlag = (from?: string): string[] => (from ? ['--from', from] : [])

export const rosterArgv = (from?: string): string[] => [BIN, 'agents', 'msg', '--roster', '--format', 'json', ...fromFlag(from)]

export const historyArgv = (chat: string, opts: { count?: number; peek?: boolean; from?: string } = {}): string[] =>
  [BIN, 'agents', 'msg', '--history', String(opts.count ?? HISTORY), ...(opts.peek ? ['--peek'] : []), '--format', 'json', ...fromFlag(opts.from), chat]

// sendArgv puts the text on stdin ('-'), so a message starting with '-' or '@' is never read as a flag or a file.
export const sendArgv = (chat: string, opts: { files?: readonly string[]; from?: string; ask?: boolean; hasText: boolean }): string[] =>
  [BIN, 'agents', 'msg', ...(opts.ask ? ['--ask'] : []), ...(opts.files ?? []).flatMap(f => ['--file', f]), ...fromFlag(opts.from), chat, ...(opts.hasText ? ['-'] : [])]

// isUnsupported: the binary predates a flag; callers stop asking instead of reporting an error.
export const isUnsupported = (r: RunResult): boolean => r.exitCode !== 0 && /not defined|unknown (flag|option)/i.test(r.stderr)

export type Fetched<T> = { ok: true; value: T } | { ok: false; unsupported: boolean; error: string }

const fetched = <T>(r: RunResult, parse: (s: string) => T | null, what: string): Fetched<T> => {
  if (isUnsupported(r)) return { ok: false, unsupported: true, error: `${what} needs a newer claude-code` }
  if (r.exitCode !== 0) return { ok: false, unsupported: false, error: plain(r.stderr, 120) || `${what} exited ${r.exitCode}` }
  const value = parse(r.stdout)

  return value === null ? { ok: false, unsupported: false, error: `${what}: unexpected output` } : { ok: true, value }
}

const attempt = async (run: Run, argv: string[], stdin?: string): Promise<RunResult> => {
  try {
    return await run(argv, stdin)
  } catch (err) {
    return { exitCode: -1, stdout: '', stderr: String(err) }
  }
}

export const fetchRoster = async (run: Run, from?: string): Promise<Fetched<Roster>> =>
  fetched(await attempt(run, rosterArgv(from)), parseRoster, 'roster')

export const fetchHistory = async (run: Run, chat: string, opts: { count?: number; peek?: boolean; from?: string } = {}): Promise<Fetched<History>> =>
  fetched(await attempt(run, historyArgv(chat, opts)), parseHistory, 'history')

// sendMessage posts text and files to a chat; it resolves to '' when sent, else to the reason.
export const sendMessage = async (run: Run, chat: string, text: string, opts: { files?: readonly string[]; from?: string; ask?: boolean } = {}): Promise<string> => {
  if (!isChat(chat)) return `not a chat: ${plain(chat, 40)}`
  if (text === '' && !(opts.files ?? []).length) return ''
  const r = await attempt(run, sendArgv(chat, { ...opts, hasText: text !== '' }), text === '' ? undefined : text)

  return r.exitCode === 0 ? '' : plain(r.stderr, 120) || `send exited ${r.exitCode}`
}
