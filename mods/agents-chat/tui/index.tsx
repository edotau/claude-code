// Full-screen chat over `claude-code agents msg`: rooms and peers on the left, the transcript and composer on the right.
import { execFile, spawn } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import readline from 'node:readline'
import { parseArgs } from 'node:util'

import { Box, Text, render, useApp, useInput, usePaste, useWindowSize } from 'ink'
import type { Key } from 'ink'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'

import {
  allChat, clip, clockTime, expandHome, familyOf, fetchHistory, fetchRoster, fileName, isChat, mentionHint, parseCommand,
  plain, receipt, relTime, sendMessage, sortChats, step, wrap,
} from '../hooks/chat.ts'
import type { History, PeerInfo, Roster, Run } from '../hooks/chat.ts'
import { nextTheme, resolveTheme } from './theme.ts'
import type { ChatTheme, ThemeName } from './theme.ts'

const USAGE = 'usage: agents-chat-tui [--chat <#room|@peer>] [--from <name>] [--theme <minimal|gemini>] [--config-dir <dir>]'
const FLAG_OPTS = {
  chat: { type: 'string' }, from: { type: 'string' }, theme: { type: 'string' }, 'config-dir': { type: 'string' }, help: { type: 'boolean', short: 'h' },
} as const
const flags = (() => {
  try {
    return parseArgs({ options: FLAG_OPTS }).values
  } catch (err) {
    console.error(`${err instanceof Error ? err.message : String(err)}\n${USAGE}`)
    process.exit(2)
  }
})()
if (flags.help) {
  console.log(USAGE)
  process.exit(0)
}
if (flags.chat !== undefined && !isChat(flags.chat)) {
  console.error(`--chat takes '#room' or '@peer', got ${JSON.stringify(flags.chat)}\n${USAGE}`)
  process.exit(2)
}
if (flags.theme !== undefined && flags.theme !== 'minimal' && flags.theme !== 'gemini') {
  console.error(`--theme takes 'minimal' or 'gemini', got ${JSON.stringify(flags.theme)}\n${USAGE}`)
  process.exit(2)
}

const CONFIG = path.resolve(flags['config-dir'] ?? process.env.CLAUDE_CONFIG_DIR ?? path.join(os.homedir(), '.claude'))
const MSGS = path.join(CONFIG, 'state', 'harness', 'msgs')
const MARKER = path.join(MSGS, '.panel-active')
const LOCAL_BIN = path.join(CONFIG, 'bin', 'claude-code')
const BIN = fs.existsSync(LOCAL_BIN) ? LOCAL_BIN : 'claude-code'
const ENV = flags['config-dir'] ? { ...process.env, CLAUDE_CONFIG_DIR: CONFIG } : process.env
const FROM = flags.from
const INIT_THEME: ThemeName = flags.theme === 'gemini' ? 'gemini' : 'minimal'

const POLL_MS = 1500
const WATCH_MS = 150
const GENERAL = '#general'
const OLD_BINARY = 'rooms and history need a newer claude-code; sending works'

const run: Run = (argv, stdin) =>
  new Promise(resolve => {
    const child = execFile(BIN, argv.slice(1), { timeout: 10000, maxBuffer: 16 << 20, env: ENV }, (err, stdout, stderr) => {
      const exitCode = err === null ? 0 : typeof err.code === 'number' ? err.code : 1
      resolve({ exitCode, stdout, stderr: stderr || (err !== null && exitCode === 1 ? err.message : '') })
    })
    child.stdin?.on('error', () => {})
    child.stdin?.end(stdin ?? '')
  })

// The marker tells terminal notices a chat panel is on screen; it is removed when the TUI exits.
const touch = (): void => {
  try {
    fs.mkdirSync(MSGS, { recursive: true })
    fs.writeFileSync(MARKER, `${Date.now()}\n`)
  } catch {
    // the marker only quiets notices
  }
}
process.on('exit', () => fs.rmSync(MARKER, { force: true }))
for (const sig of ['SIGINT', 'SIGTERM', 'SIGHUP'] as const) process.on(sig, () => process.exit(0))

const same = <T,>(a: T, b: T): boolean => JSON.stringify(a) === JSON.stringify(b)

type Live = { picked: string; isBusy: boolean; isAgain: boolean; isSupported: boolean }
type Apply = { roster: (r: Roster) => void; history: (h: History) => void; note: (s: string) => void }

// loadStore reads the roster and the picked chat's history once; an old binary is noted and not asked again.
async function loadStore(live: Live, apply: Apply): Promise<void> {
  if (!live.isSupported) return
  const got = await fetchRoster(run, FROM)
  if (!got.ok) {
    live.isSupported = !got.unsupported

    return apply.note(got.unsupported ? OLD_BINARY : got.error)
  }
  apply.roster(got.value)
  const chat = live.picked || allChat(got.value)
  const log = await fetchHistory(run, chat, FROM ? { from: FROM } : {})
  if (!log.ok) return apply.note(log.unsupported ? OLD_BINARY : log.error)
  if (chat === (live.picked || allChat(got.value))) apply.history(log.value)
}

// useChat owns the store reads: live Go watch stream with poll/fs fallback.
function useChat() {
  const [roster, setRoster] = useState<Roster | null>(null)
  const [history, setHistory] = useState<History | null>(null)
  const [picked, setPicked] = useState(flags.chat ?? '')
  const [note, setNote] = useState('')
  const live = useRef<Live>({ picked, isBusy: false, isAgain: false, isSupported: true }).current

  // One load at a time; a refresh asked for meanwhile runs once more after it.
  const refresh = useCallback(async () => {
    live.isAgain = live.isBusy
    if (live.isBusy) return
    live.isBusy = true
    const apply: Apply = {
      roster: r => setRoster(prev => (same(prev, r) ? prev : r)),
      history: h => setHistory(prev => (same(prev, h) ? prev : h)),
      note: setNote,
    }
    try {
      do {
        live.isAgain = false
        await loadStore(live, apply)
      } while (live.isAgain)
    } finally {
      live.isBusy = false
    }
  }, [live])

  const open = useCallback((chat: string) => {
    if (chat !== live.picked) setHistory(null)
    live.picked = chat
    setPicked(chat)
    void refresh()
  }, [live, refresh])

  const activeChat = picked || allChat(roster)
  useEffect(() => streamStore(activeChat, {
    roster: r => setRoster(prev => (same(prev, r) ? prev : r)),
    history: h => setHistory(prev => (same(prev, h) ? prev : h)),
    note: setNote,
  }, refresh), [activeChat, refresh])

  return { roster, history, chat: activeChat, note, setNote, open, refresh }
}

type WatchSnapshot = { type?: string; roster?: Roster; history?: History }

// streamStore keeps one persistent `agents msg --watch --format json` Go stream open; falls back to watchStore if unsupported.
function streamStore(chat: string, apply: Apply, refresh: () => Promise<void>): () => void {
  const args = ['agents', 'msg', chat, '--watch', '--history', '50', '--format', 'json', ...(FROM ? ['--from', FROM] : [])]
  let fallbackStop: (() => void) | undefined
  let stopped = false
  const child = spawn(BIN, args, { env: ENV, stdio: ['ignore', 'pipe', 'pipe'] })
  const rl = readline.createInterface({ input: child.stdout })
  rl.on('line', line => {
    const trimmed = line.trim()
    if (!trimmed) return
    try {
      const ev = JSON.parse(trimmed) as WatchSnapshot
      if (ev.roster) apply.roster(ev.roster)
      if (ev.history) apply.history(ev.history)
    } catch {
      // ignore partial or malformed line
    }
  })
  const fallback = (): void => {
    if (!stopped && !fallbackStop) fallbackStop = watchStore(refresh)
  }
  child.on('exit', code => {
    if (code !== 0) fallback()
  })
  child.on('error', fallback)
  return () => {
    stopped = true
    rl.close()
    child.kill('SIGTERM')
    fallbackStop?.()
  }
}

// watchStore starts the poll and the file watch and returns their stop; cursor and marker writes are not news.
function watchStore(refresh: () => Promise<void>): () => void {
  let timer: NodeJS.Timeout | undefined
  const beat = (): void => {
    touch()
    void refresh()
  }
  beat()
  const poll = setInterval(beat, POLL_MS)
  let watcher: fs.FSWatcher | undefined
  try {
    watcher = fs.watch(MSGS, { recursive: true }, (_event, file) => {
      if (file !== null && /(\.panel-active|\.seq|\.lock|\.tmp)$|(^|[\\/])members[\\/]/.test(file)) return
      clearTimeout(timer)
      timer = setTimeout(() => void refresh(), WATCH_MS)
    })
    watcher.on('error', () => {})
  } catch {
    // no store yet, or no recursive watch here: the poll alone keeps the view current
  }

  return () => {
    clearInterval(poll)
    clearTimeout(timer)
    watcher?.close()
  }
}

type Item = { chat: string; label: string; unread: number; peer?: PeerInfo }

// sidebarItems: the pinned rooms and the roster's rooms, then every peer and DM, online first.
function sidebarItems(roster: Roster | null, active: string): { rooms: Item[]; peers: Item[] } {
  const chats = sortChats(roster?.chats ?? [])
  const unread = (chat: string): number => chats.find(c => c.chat === chat)?.unread ?? 0
  const roomNames = [allChat(roster), GENERAL, ...chats.filter(c => c.kind === 'room').map(c => c.chat), ...(active.startsWith('#') ? [active] : [])]
  const known = (roster?.peers ?? []).filter(p => p.name !== roster?.self)
  const extra = [...chats.filter(c => c.kind === 'dm').map(c => c.chat), ...(active.startsWith('@') ? [active] : [])]
    .map(c => c.slice(1))
    .filter(n => n !== 'all' && n !== roster?.self && !known.some(p => p.name === n))
  const peers: PeerInfo[] = [...known, ...[...new Set(extra)].map(name => ({ name, kind: 'claude' as const, online: false }))]
  peers.sort((a, b) => Number(b.online) - Number(a.online) || a.name.localeCompare(b.name))

  return {
    rooms: [...new Set(roomNames)].map(chat => ({ chat, label: chat, unread: unread(chat) })),
    peers: peers.map(peer => ({ chat: `@${peer.name}`, label: peer.name, unread: unread(`@${peer.name}`), peer })),
  }
}

function SideRow(p: { item: Item; isActive: boolean; isCursor: boolean; sideW: number; th: ChatTheme }) {
  const { item, isActive, isCursor, sideW, th } = p
  const badge = item.unread > 0 ? ` ${item.unread} ` : ''
  const tag = plain(item.peer?.model ?? item.peer?.status ?? '', 12)
  const nameMax = Math.max(6, sideW - 7 - (badge ? badge.length + 1 : 0) - (tag ? tag.length + 1 : 0))
  const name = clip(plain(item.label, 40), nameMax)
  const bg = isCursor || isActive ? th.activeBg : undefined
  const nameColor = isCursor ? th.bright : item.peer ? th.family[familyOf(item.label)] : isActive ? th.accent : th.text

  return (
    <Box width={sideW - 4}>
      <Text wrap="truncate" backgroundColor={bg} bold={isActive || isCursor || item.unread > 0}>
        <Text color={isActive || isCursor ? th.accent : th.muted}>{isActive ? '▸ ' : '  '}</Text>
        {item.peer && <Text color={item.peer.online ? th.online : th.offline}>{item.peer.online ? '●' : '○'} </Text>}
        <Text color={nameColor}>{name}</Text>
        {badge !== '' && <Text backgroundColor={th.badgeBg} color={th.badgeFg} bold> {badge.trim()} </Text>}
        {tag !== '' && <Text color={th.muted}> {tag}</Text>}
      </Text>
    </Box>
  )
}

function Sidebar(p: { rooms: Item[]; peers: Item[]; active: string; cursor: number; isFocused: boolean; rows: number; sideW: number; th: ChatTheme }) {
  const { th, sideW } = p
  const row = (item: Item, i: number) => (
    <SideRow key={item.chat} item={item} isActive={item.chat === p.active} isCursor={p.isFocused && i === p.cursor} sideW={sideW} th={th} />
  )
  const room = Math.max(2, p.rows - 6)
  const rooms = p.rooms.slice(0, Math.max(1, Math.min(p.rooms.length, room - Math.min(p.peers.length, Math.floor(room / 2)))))
  const peers = p.peers.slice(0, Math.max(0, room - rooms.length))

  return (
    <Box width={sideW} height={p.rows} flexDirection="column" borderStyle="round" borderColor={p.isFocused ? th.focusBorder : th.idleBorder} paddingX={1}>
      <Text bold color={th.section}>ROOMS</Text>
      {rooms.map(row)}
      <Box marginTop={1}><Text bold color={th.section}>LIVE PEERS</Text></Box>
      {peers.length === 0 && <Text color={th.muted}>none online yet</Text>}
      {peers.map((item, i) => row(item, p.rooms.length + i))}
    </Box>
  )
}

type Line = { blank?: boolean; time?: string; from?: string; text: string; tail?: string; mark?: string; isNew?: boolean }

// linesOf lays the transcript out as screen rows with a breathing line between different senders.
function linesOf(history: History | null, width: number, nowMs: number): Line[] {
  if (history === null) return []
  const out: Line[] = []
  let prevFrom = ''
  for (const m of history.messages) {
    if (prevFrom !== '' && prevFrom !== m.from) out.push({ blank: true, text: '' })
    prevFrom = m.from
    const time = `${clockTime(m.ts)} ${relTime(m.ts, nowMs).padStart(3)}`
    const tail = (m.files ?? []).map(f => ` [📎 ${plain(fileName(f.path), 30)}]`).join('')
    const mark = receipt(m, history.self, history.members)
    const body = wrap(m.text, Math.max(12, width - time.length - m.from.length - 5))
    const rows: Line[] = body.map((text, i) =>
      (i === 0 ? { time, from: m.from, text, isNew: m.unread === true } : { text: `${' '.repeat(time.length + 3)}${text}`, isNew: m.unread === true }),
    )
    rows[rows.length - 1] = { ...rows[rows.length - 1]!, tail, mark }
    out.push(...rows)
  }

  return out
}

function Row({ line: l, th }: { line: Line; th: ChatTheme }) {
  if (l.blank) return <Text> </Text>
  const family = familyOf(l.from ?? '')
  const bar = l.isNew ? '▎ ' : '  '

  return (
    <Text wrap="truncate">
      <Text color={l.isNew ? th.warn : th.idleBorder}>{bar}</Text>
      {l.from !== undefined && <Text color={th.muted}>{l.time} </Text>}
      {l.from !== undefined && <Text color={th.family[family]} bold>{l.from} </Text>}
      <Text color={l.isNew ? th.bright : th.text} bold={l.isNew === true}>{l.text}</Text>
      {l.tail ? <Text color={th.badgeFg}>{l.tail}</Text> : null}
      {l.mark ? <Text color={l.mark === '✓✓' ? th.online : th.muted} bold={l.mark === '✓✓'}> {l.mark}</Text> : null}
    </Text>
  )
}

function Transcript({ lines, rows, offset, isLoading, th }: { lines: Line[]; rows: number; offset: number; isLoading: boolean; th: ChatTheme }) {
  const end = lines.length - offset
  const shown = lines.slice(Math.max(0, end - rows), end)
  const empty = isLoading ? 'loading…' : 'no messages yet — type below and press Enter'

  return (
    <Box height={rows} flexDirection="column" justifyContent="flex-end">
      {shown.length === 0 && <Text color={th.muted}>  {empty}</Text>}
      {shown.map((l, i) => <Row key={i} line={l} th={th} />)}
    </Box>
  )
}

function KeyCap({ k, label, th }: { k: string; label: string; th: ChatTheme }) {
  return (
    <Text>
      <Text bold color={th.accent}>{k}</Text>
      <Text color={th.muted}> {label}</Text>
    </Text>
  )
}

function Header(p: { chat: string; history: History | null; roster: Roster | null; width: number; offset: number; th: ChatTheme }) {
  const { chat, history, roster, width, offset, th } = p
  const members = history?.members ?? roster?.chats.find(c => c.chat === chat)?.members ?? []
  const online = (roster?.peers ?? []).filter(peer => peer.online).length
  const who = clip(members.length ? ` · ${members.join(', ')}` : '', Math.max(0, width - chat.length - 30))
  const rule = '─'.repeat(Math.max(1, width))
  const title = (
    <Text wrap="truncate">
      <Text bold color={th.accent}>{chat}</Text>
      <Text color={th.text}>{who}</Text>
      <Text color={th.online} bold> · ● {online} online</Text>
      {offset > 0 && <Text color={th.warn} bold> · ↑{offset}</Text>}
    </Text>
  )

  return (
    <Box flexDirection="column" height={3}>
      <Box backgroundColor={th.activeBg} paddingX={1} width={width}>{title}</Box>
      <Text wrap="truncate">
        {' '}<KeyCap k="Tab" label="pane" th={th} /><Text color={th.idleBorder}> · </Text>
        <KeyCap k="n" label="new" th={th} /><Text color={th.idleBorder}> · </Text>
        <KeyCap k="r" label="refresh" th={th} /><Text color={th.idleBorder}> · </Text>
        <KeyCap k="t" label={`theme:${th.name}`} th={th} /><Text color={th.idleBorder}> · </Text>
        <KeyCap k="Esc" label="close" th={th} />
      </Text>
      <Text color={th.idleBorder} wrap="truncate">{rule}</Text>
    </Box>
  )
}

function Composer(p: { chat: string; draft: string; hint: string; isNote: boolean; isFocused: boolean; width: number; th: ChatTheme }) {
  const { th } = p
  const room = Math.max(4, p.width - p.chat.length - 8)
  const shown = Array.from(p.draft).slice(-room).join('')
  const line = (
    <Text wrap="truncate">
      <Text bold color={p.isFocused ? th.accent : th.muted}>{p.chat} › </Text>
      <Text color={th.bright}>{shown}</Text>
      {p.isFocused ? <Text color={th.accent} bold>█</Text> : null}
    </Text>
  )

  return (
    <Box flexDirection="column" height={4}>
      <Box borderStyle="round" borderColor={p.isFocused ? th.accent : th.idleBorder} paddingX={1}>{line}</Box>
      <Text color={p.isNote ? th.warn : th.muted} bold={p.isNote} wrap="truncate"> {p.hint}</Text>
    </Box>
  )
}

const HELP = 'Enter send · ↑/↓ PgUp/PgDn scroll · /dm @name · /room #name · /all <msg> · /attach <path>'
const DRAFT_MAX = 4000
const NOTE_MAX = 120

// useLive is state that is also readable at once: keys arriving in one stdin chunk each see the one before.
function useLive<T>(initial: T) {
  const [value, setValue] = useState(initial)
  const ref = useRef(value)
  const set = useCallback((to: T | ((prev: T) => T)) => {
    ref.current = typeof to === 'function' ? (to as (prev: T) => T)(ref.current) : to
    setValue(ref.current)
  }, [])

  return [value, set, ref] as const
}

type Chat = ReturnType<typeof useChat>
type Focus = 'compose' | 'side'
type Keys = { chat: Chat; items: Item[]; hints: string[]; page: number; scroll: (by: number) => void; go: (chat: string) => void; cycleTheme: () => void }

// useComposer holds the draft and the held attachments, and sends one line.
function useComposer(chat: Chat, go: (chat: string) => void) {
  const [draft, setDraft, typed] = useLive('')
  const [files, setFiles, held] = useLive<string[]>([])
  const submit = async (): Promise<void> => {
    const next = step(parseCommand(typed.current, chat.chat, allChat(chat.roster)), chat.chat, held.current)
    setDraft('')
    go(next.chat)
    const paths = (next.send?.files ?? []).map(f => path.resolve(expandHome(f, os.homedir())))
    const failed = next.send ? await sendMessage(run, next.send.chat, next.send.text, { files: paths, ...(FROM ? { from: FROM } : {}) }) : ''
    setFiles(failed !== '' && next.send ? next.send.files : next.files)
    chat.setNote(failed || next.note)
    void chat.refresh()
  }
  const send = (): void => void submit().catch(err => chat.setNote(plain(String(err), NOTE_MAX)))

  return { draft, typed, setDraft, files, send }
}

type Composing = ReturnType<typeof useComposer>
type Side = { at: number; move: (to: number) => void; focusCompose: () => void; exit: () => void }

// sideKey: arrows move the cursor, Enter opens the chat under it, n starts a new room or DM, t cycles theme.
function sideKey(k: Keys, c: Composing, s: Side, input: string, key: Key): void {
  const delta = key.upArrow ? -1 : key.downArrow ? 1 : 0
  if (delta !== 0) return s.move(Math.max(0, Math.min(k.items.length - 1, s.at + delta)))
  const actions: Record<string, () => void> = {
    r: () => void k.chat.refresh(),
    t: k.cycleTheme,
    q: s.exit,
    n: () => { c.setDraft('/room #'); s.focusCompose() },
  }
  if (actions[input]) return actions[input]()
  const item = k.items[s.at]
  if (key.return && item !== undefined) {
    k.go(item.chat)
    s.focusCompose()
  }
}

// typeText appends typed text; text and Enter arriving in one chunk are one input, cut at the newline and sent.
function typeText(c: Composing, input: string): void {
  const [line = '', ...rest] = input.split(/[\r\n]/)
  c.setDraft(d => d + plain(line, DRAFT_MAX))
  if (rest.length > 0) c.send()
}

function composeKey(k: Keys, c: Composing, input: string, key: Key): void {
  if (key.upArrow || key.downArrow) return k.scroll(key.upArrow ? 1 : -1)
  if (key.return) return c.send()
  if (key.backspace || key.delete) return c.setDraft(d => Array.from(d).slice(0, -1).join(''))
  if (key.ctrl) return input === 'u' ? c.setDraft('') : undefined
  if (!key.meta && input !== '') typeText(c, input)
}

// useKeys routes the keyboard: Esc, Tab and paging everywhere, then the focused pane's own keys.
function useKeys(k: Keys, c: Composing) {
  const { exit } = useApp()
  const [focus, setFocus, where] = useLive<Focus>('compose')
  const [cursor, setCursor, live] = useLive(0)
  const last = k.items.length - 1

  useInput((input, key) => {
    const hint = where.current === 'compose' ? k.hints[0] : undefined
    if (key.escape) return c.typed.current !== '' ? c.setDraft('') : exit()
    if (key.pageUp || key.pageDown) return k.scroll(key.pageUp ? k.page : -k.page)
    if (key.tab && hint) return c.setDraft(d => `${d.replace(/@[\w.-]*$/, '')}${hint} `)
    if (key.tab) return setFocus(f => (f === 'compose' ? 'side' : 'compose'))
    if (where.current === 'compose') return composeKey(k, c, input, key)

    return sideKey(k, c, { at: Math.min(live.current, last), move: setCursor, focusCompose: () => setFocus('compose'), exit }, input, key)
  })
  usePaste(text => c.setDraft(d => `${d}${d === '' || d.endsWith(' ') ? '' : ' '}${plain(text, DRAFT_MAX)}`))

  return { focus, cursor: Math.min(cursor, last) }
}

function App() {
  const { columns, rows } = useWindowSize()
  const chat = useChat()
  const [themeName, setThemeName] = useState<ThemeName>(INIT_THEME)
  const [offset, setOffset] = useState(0)
  const th = resolveTheme(themeName)
  const sideW = Math.min(34, Math.max(26, Math.floor(columns * 0.26)))
  const side = useMemo(() => sidebarItems(chat.roster, chat.chat), [chat.roster, chat.chat])
  const width = Math.max(24, columns - sideW - 1)
  const bodyRows = Math.max(3, rows - 7)
  const lines = useMemo(() => linesOf(chat.history, width, Date.now()), [chat.history, width])
  const scroll = (by: number): void => setOffset(o => Math.max(0, Math.min(Math.max(0, lines.length - bodyRows), o + by)))
  const go = (to: string): void => {
    setOffset(0)
    if (to !== chat.chat) chat.open(to)
  }
  const cycleTheme = useCallback(() => setThemeName(prev => nextTheme(prev)), [])
  const composer = useComposer(chat, go)
  const hints = mentionHint(composer.draft, chat.roster?.peers ?? [])
  const keys = useKeys({ chat, items: [...side.rooms, ...side.peers], hints, page: bodyRows - 1, scroll, go, cycleTheme }, composer)
  const held = composer.files.length ? `📎 ${composer.files.map(f => plain(fileName(f), 24)).join(', ')} · ` : ''
  const hint = hints.length ? `Tab completes: ${hints.join('  ')}` : `${held}${chat.note || HELP}`

  return (
    <Box width={columns} height={rows}>
      <Sidebar rooms={side.rooms} peers={side.peers} active={chat.chat} cursor={keys.cursor} isFocused={keys.focus === 'side'} rows={rows} sideW={sideW} th={th} />
      <Box flexDirection="column" width={width} paddingLeft={1}>
        <Header chat={chat.chat} history={chat.history} roster={chat.roster} width={width} offset={offset} th={th} />
        <Transcript lines={lines} rows={bodyRows} offset={offset} isLoading={chat.history === null && chat.note === ''} th={th} />
        <Composer chat={chat.chat} draft={composer.draft} hint={hint} isNote={chat.note !== '' || hints.length > 0} isFocused={keys.focus === 'compose'} width={width} th={th} />
      </Box>
    </Box>
  )
}

if (!process.stdin.isTTY) {
  console.error('agents-chat-tui needs a terminal: run it in a tmux popup, a split or a terminal tab')
  process.exit(2)
}
await render(<App />, { alternateScreen: true }).waitUntilExit()
process.exit(0)
