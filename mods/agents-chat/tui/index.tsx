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
  FAMILY_COLOR, allChat, clip, clockTime, expandHome, familyOf, fetchHistory, fetchRoster, fileName, isChat, mentionHint, parseCommand,
  plain, receipt, relTime, sendMessage, sortChats, step, wrap,
} from '../hooks/chat.ts'
import type { History, PeerInfo, Roster, Run } from '../hooks/chat.ts'

const USAGE = 'usage: agents-chat-tui [--chat <#room|@peer>] [--from <name>] [--config-dir <dir>]'
const flags = (() => {
  try {
    return parseArgs({ options: { chat: { type: 'string' }, from: { type: 'string' }, 'config-dir': { type: 'string' }, help: { type: 'boolean', short: 'h' } } }).values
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

const CONFIG = path.resolve(flags['config-dir'] ?? process.env.CLAUDE_CONFIG_DIR ?? path.join(os.homedir(), '.claude'))
const MSGS = path.join(CONFIG, 'state', 'harness', 'msgs')
const MARKER = path.join(MSGS, '.panel-active')
const LOCAL_BIN = path.join(CONFIG, 'bin', 'claude-code')
const BIN = fs.existsSync(LOCAL_BIN) ? LOCAL_BIN : 'claude-code'
const ENV = flags['config-dir'] ? { ...process.env, CLAUDE_CONFIG_DIR: CONFIG } : process.env
const FROM = flags.from

const POLL_MS = 1500
const WATCH_MS = 150
const SIDE = 28
const GENERAL = '#general'
const OLD_BINARY = 'rooms and history need a newer claude-code; sending works'
const KEYS = '[Tab] switch pane  [n] new room/dm  [r] refresh  [q/Esc] close'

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

// useChat owns the store reads: a poll every 1.5 s, plus one right after the message store changes on disk.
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

function SideRow({ item, isActive, isCursor }: { item: Item; isActive: boolean; isCursor: boolean }) {
  const badge = item.unread > 0 ? ` [${item.unread}]` : ''
  const tag = plain(item.peer?.model ?? item.peer?.status ?? '', 12)
  const name = clip(plain(item.label, 40), SIDE - 7 - badge.length - (tag ? tag.length + 1 : 0))

  return (
    <Text wrap="truncate" inverse={isCursor} bold={isActive || item.unread > 0}>
      {isActive ? '▸' : ' '}
      {item.peer && <Text color={item.peer.online ? 'green' : undefined} dimColor={!item.peer.online}>{item.peer.online ? '●' : '○'} </Text>}
      <Text color={item.peer ? FAMILY_COLOR[familyOf(item.label)] : undefined}>{name}</Text>
      <Text color="yellow">{badge}</Text>
      {tag !== '' && <Text dimColor> {tag}</Text>}
    </Text>
  )
}

function Sidebar(p: { rooms: Item[]; peers: Item[]; active: string; cursor: number; isFocused: boolean; rows: number }) {
  const row = (item: Item, i: number) => <SideRow key={item.chat} item={item} isActive={item.chat === p.active} isCursor={p.isFocused && i === p.cursor} />
  const room = Math.max(2, p.rows - 5)
  const rooms = p.rooms.slice(0, Math.max(1, Math.min(p.rooms.length, room - Math.min(p.peers.length, Math.floor(room / 2)))))
  const peers = p.peers.slice(0, Math.max(0, room - rooms.length))

  return (
    <Box width={SIDE} height={p.rows} flexDirection="column" borderStyle="single" borderColor={p.isFocused ? 'cyan' : 'gray'} paddingX={1}>
      <Text bold dimColor>ROOMS</Text>
      {rooms.map(row)}
      <Text bold dimColor>LIVE PEERS</Text>
      {peers.length === 0 && <Text dimColor>none yet</Text>}
      {peers.map((item, i) => row(item, p.rooms.length + i))}
    </Box>
  )
}

type Line = { time?: string; from?: string; text: string; tail?: string; mark?: string; isNew?: boolean }

// linesOf lays the transcript out as screen rows: sender and time on a message's first row, pills and receipt on its last.
function linesOf(history: History | null, width: number, nowMs: number): Line[] {
  if (history === null) return []

  return history.messages.flatMap(m => {
    const time = `${clockTime(m.ts)} ${relTime(m.ts, nowMs).padStart(3)}`
    const tail = (m.files ?? []).map(f => ` [📎 ${plain(fileName(f.path), 30)}]`).join('')
    const mark = receipt(m, history.self, history.members)
    const body = wrap(m.text, Math.max(10, width - time.length - m.from.length - 2))
    const rows: Line[] = body.map((text, i) => (i === 0 ? { time, from: m.from, text, isNew: m.unread === true } : { text: `${' '.repeat(time.length + 1)}${text}` }))
    rows[rows.length - 1] = { ...rows[rows.length - 1]!, tail, mark }

    return rows
  })
}

function Row({ line: l }: { line: Line }) {
  const family = familyOf(l.from ?? '')

  return (
    <Text wrap="truncate">
      {l.from !== undefined && <Text dimColor>{l.time} </Text>}
      {l.from !== undefined && <Text color={FAMILY_COLOR[family]} bold={family === 'owner' || l.isNew}>{l.from} </Text>}
      {l.text}
      <Text color="yellow">{l.tail}</Text>
      {l.mark ? <Text color={l.mark === '✓✓' ? 'green' : undefined} dimColor={l.mark === '✓'}> {l.mark}</Text> : null}
    </Text>
  )
}

function Transcript({ lines, rows, offset, isLoading }: { lines: Line[]; rows: number; offset: number; isLoading: boolean }) {
  const end = lines.length - offset
  const shown = lines.slice(Math.max(0, end - rows), end)
  const empty = isLoading ? 'loading…' : 'no messages yet: type one below'

  return (
    <Box height={rows} flexDirection="column" justifyContent="flex-end">
      {shown.length === 0 && <Text dimColor>{empty}</Text>}
      {shown.map((l, i) => <Row key={i} line={l} />)}
    </Box>
  )
}

function Header({ chat, history, roster, width, offset }: { chat: string; history: History | null; roster: Roster | null; width: number; offset: number }) {
  const members = history?.members ?? roster?.chats.find(c => c.chat === chat)?.members ?? []
  const online = (roster?.peers ?? []).filter(p => p.online).length
  const who = members.length ? ` · ${members.join(', ')}` : ''

  return (
    <Box flexDirection="column" height={2}>
      <Text wrap="truncate"><Text bold color="cyan">{chat}</Text>{clip(who, Math.max(0, width - chat.length - 22))}<Text dimColor> · {online} online{offset > 0 ? ` · ↑${offset}` : ''}</Text></Text>
      <Text dimColor wrap="truncate">{KEYS}</Text>
    </Box>
  )
}

function Composer(p: { chat: string; draft: string; hint: string; isFocused: boolean; width: number }) {
  const room = Math.max(4, p.width - p.chat.length - 8)
  const shown = Array.from(p.draft).slice(-room).join('')

  return (
    <Box flexDirection="column" height={4}>
      <Box borderStyle="single" borderColor={p.isFocused ? 'cyan' : 'gray'} paddingX={1}>
        <Text wrap="truncate"><Text dimColor>{p.chat} › </Text>{shown}{p.isFocused ? <Text inverse> </Text> : null}</Text>
      </Box>
      <Text dimColor wrap="truncate"> {p.hint}</Text>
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
type Keys = { chat: Chat; items: Item[]; hints: string[]; page: number; scroll: (by: number) => void; go: (chat: string) => void }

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

// sideKey: arrows move the cursor, Enter opens the chat under it, n starts a new room or DM.
function sideKey(k: Keys, c: Composing, s: Side, input: string, key: Key): void {
  const item = k.items[s.at]
  if (key.upArrow || key.downArrow) return s.move(Math.max(0, Math.min(k.items.length - 1, s.at + (key.upArrow ? -1 : 1))))
  if (input === 'r') return void k.chat.refresh()
  if (input === 'q') return s.exit()
  const isOpening = key.return && item !== undefined
  if (isOpening) k.go(item.chat)
  if (input === 'n') c.setDraft('/room #')
  if (input === 'n' || isOpening) s.focusCompose()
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
  const [offset, setOffset] = useState(0)
  const side = useMemo(() => sidebarItems(chat.roster, chat.chat), [chat.roster, chat.chat])
  const width = Math.max(20, columns - SIDE - 1)
  const bodyRows = Math.max(3, rows - 6)
  const lines = useMemo(() => linesOf(chat.history, width, Date.now()), [chat.history, width])
  const scroll = (by: number): void => setOffset(o => Math.max(0, Math.min(Math.max(0, lines.length - bodyRows), o + by)))
  const go = (to: string): void => {
    setOffset(0)
    if (to !== chat.chat) chat.open(to)
  }
  const composer = useComposer(chat, go)
  const hints = mentionHint(composer.draft, chat.roster?.peers ?? [])
  const keys = useKeys({ chat, items: [...side.rooms, ...side.peers], hints, page: bodyRows - 1, scroll, go }, composer)
  const held = composer.files.length ? `📎 ${composer.files.map(f => plain(fileName(f), 24)).join(', ')} · ` : ''
  const hint = hints.length ? `Tab completes: ${hints.join('  ')}` : `${held}${chat.note || HELP}`

  return (
    <Box width={columns} height={rows}>
      <Sidebar rooms={side.rooms} peers={side.peers} active={chat.chat} cursor={keys.cursor} isFocused={keys.focus === 'side'} rows={rows} />
      <Box flexDirection="column" width={width} paddingLeft={1}>
        <Header chat={chat.chat} history={chat.history} roster={chat.roster} width={width} offset={offset} />
        <Transcript lines={lines} rows={bodyRows} offset={offset} isLoading={chat.history === null && chat.note === ''} />
        <Composer chat={chat.chat} draft={composer.draft} hint={hint} isFocused={keys.focus === 'compose'} width={width} />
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
