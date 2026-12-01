import { atom, read, update } from 'claude-code'
import type { EngineInterface, Register, RenderChildren } from 'claude-code'

import {
  FAMILY_COLOR, allChat, answeringPeers, clip, expandHome, familyOf, fetchHistory, fetchRoster, fileName, isChat, onlinePeers, parseCommand, plain, receipt, relTime,
  sendMessage, sortChats, step, totalUnread,
} from './chat'
import type { History, HistoryMessage, Roster, Run } from './chat'

const PANE = 'agents-chat'
const TITLE = 'Agent Chat'

const roster = atom({ plugin: 'agents-chat', key: 'roster' } as const, null)
const history = atom({ plugin: 'agents-chat', key: 'history' } as const, null)
const active = atom({ plugin: 'agents-chat', key: 'active' } as const, '')
const isOpen = atom({ plugin: 'agents-chat', key: 'isOpen' } as const, false)
const isBand = atom({ plugin: 'agents-chat', key: 'isBand' } as const, false)
const isSupported = atom({ plugin: 'agents-chat', key: 'isSupported' } as const, true)
const draft = atom({ plugin: 'agents-chat', key: 'draft' } as const, '')
const files = atom({ plugin: 'agents-chat', key: 'files' } as const, [] as string[])
const note = atom({ plugin: 'agents-chat', key: 'note' } as const, '')
const polledAt = atom({ plugin: 'agents-chat', key: 'polledAt' } as const, 0)

const OPEN_MS = 3000
const CLOSED_MS = 15000
const SLACK_MS = 500
const MIN_ROWS = 12
const MAX_ROWS = 18
const CHATS_SHOWN = 8
const PEERS_SHOWN = 10
const OLD_BINARY = 'rooms and history need a newer claude-code; sending works'

type Ui = ReturnType<EngineInterface['ui']['resolve']>
type View = { roster: Roster | null; history: History | null; chat: string; draft: string; files: readonly string[]; note: string; nowMs: number; rows: number; columns: number }

const runner = ($: EngineInterface): Run => async (argv, stdin) => {
  const r = await $.process.run(argv, { timeoutMs: 10000, ...(stdin === undefined ? {} : { stdin }) })

  return { exitCode: r.exitCode, stdout: r.stdout, stderr: r.stderr }
}

// The marker tells terminal notices a chat panel is on screen; it is rewritten on every open poll.
const marker = async ($: EngineInterface): Promise<string> => {
  const dir = (await $.env.get('CLAUDE_CONFIG_DIR')) || `${(await $.env.get('HOME')) ?? ''}/.claude`

  return `${dir}/state/harness/msgs/.panel-active`
}

const touch = async ($: EngineInterface, nowMs: number): Promise<void> => {
  try {
    await $.fs.write(await marker($), `${nowMs}\n`)
  } catch {
    // the marker only quiets notices; the pane works without it
  }
}

const untouch = async ($: EngineInterface): Promise<void> => {
  try {
    await $.process.run(['rm', '-f', await marker($)], { timeoutMs: 5000 })
  } catch {
    // a marker left behind goes stale by its timestamp
  }
}

const current = async ($: EngineInterface): Promise<string> => (await read($, active)) || allChat(await read($, roster))

// poll reads the roster, and the active chat's history while the pane is open; an old binary is noted once.
async function poll($: EngineInterface): Promise<void> {
  const nowMs = await $.clock.now()
  await update($, polledAt, () => nowMs)
  const open = await read($, isOpen)
  if (open) await touch($, nowMs)
  if (!(await read($, isSupported))) return
  const run = runner($)
  const got = await fetchRoster(run)
  if (!got.ok) {
    if (got.unsupported) await update($, isSupported, () => false)
    await update($, note, () => (got.unsupported ? OLD_BINARY : got.error))

    return
  }
  await update($, roster, () => got.value)
  if (!open) return
  const chat = await current($)
  const log = await fetchHistory(run, chat)
  if (log.ok && chat === (await current($))) await update($, history, () => log.value)
  if (!log.ok) await update($, note, () => (log.unsupported ? OLD_BINARY : log.error))
}

// inFlight keeps polls from overlapping; a forced tick that finds one running asks for one more after it.
let inFlight = false
let isAgain = false

async function tick($: EngineInterface, force: boolean): Promise<void> {
  if (inFlight) {
    isAgain = isAgain || force

    return
  }
  inFlight = true
  try {
    const wait = (await read($, isOpen)) ? OPEN_MS : CLOSED_MS
    if (force || (await $.clock.now()) - (await read($, polledAt)) >= wait - SLACK_MS) await poll($)
    if (isAgain) {
      isAgain = false
      await poll($)
    }
  } catch {
    // a failed tick waits for the next one; a handler must never throw
  } finally {
    inFlight = false
  }
}

// guard wraps a press or input handler: a rejection there would unload the mod.
const guard = (fn: () => Promise<unknown>) => async (): Promise<void> => {
  try {
    await fn()
  } catch {
    // dropped: the next poll redraws from the store
  }
}

const show = async ($: EngineInterface, chat: string): Promise<void> => {
  if (chat !== (await current($))) await update($, history, () => null)
  await update($, active, () => chat)
  await update($, note, () => '')
  void tick($, true)
}

// openPane asks for the pane; where no surface seats it the same body is drawn above the prompt.
const openPane = async ($: EngineInterface): Promise<void> => {
  await update($, isOpen, () => true)
  let isPlaced = false
  try {
    isPlaced = (await $.ui.open({ id: PANE, title: TITLE, focus: true })).isPlaced
  } catch {
    // no pane on this surface: the band stands in
  }
  await update($, isBand, () => !isPlaced)
  void tick($, true)
}

const closePane = async ($: EngineInterface): Promise<void> => {
  await update($, isOpen, () => false)
  await update($, isBand, () => false)
  await untouch($)
  try {
    await $.ui.close({ id: PANE })
  } catch {
    // already gone
  }
}

const flip = async ($: EngineInterface): Promise<boolean> => {
  const open = !(await read($, isOpen))
  await (open ? openPane($) : closePane($))

  return open
}

// submit runs one composer line: /room, /dm, /all and /attach, else a message to the active chat.
const submit = async ($: EngineInterface, value: string): Promise<void> => {
  const chat = await current($)
  const next = step(parseCommand(value, chat, allChat(await read($, roster))), chat, await read($, files))
  await update($, draft, () => '')
  if (next.chat !== chat) await show($, next.chat)
  let said = next.note
  if (next.send) {
    const home = (await $.env.get('HOME')) ?? ''
    said = await sendMessage(runner($), next.send.chat, next.send.text, {
      files: next.send.files.map(f => expandHome(f, home)),
      ask: next.send.chat.startsWith('#'),
    })
  }
  const kept = said !== '' && next.send ? next.send.files : next.files
  await update($, files, () => kept)
  await update($, note, () => said)
  void tick($, true)
}

const chatLabel = (v: View): string => {
  const members = v.history?.members ?? v.roster?.chats.find(c => c.chat === v.chat)?.members ?? []
  const busy = answeringPeers(v.roster, v.chat).map(p => p.name)
  const answering = busy.length ? ` · answering: ${busy.join(', ')}` : ''

  return `${v.chat}${members.length ? ` · ${members.length} members` : ''} · ${onlinePeers(v.roster).length} online${answering}`
}

function header($: EngineInterface, { Box, Button, Text }: Ui, v: View) {
  return (
    <Box>
      <Text bold>{clip(chatLabel(v), Math.max(20, v.columns - 18))}</Text>
      <Text> </Text>
      <Button key="refresh" label="Refresh" onPress={guard(() => tick($, true))} />
      <Text> </Text>
      <Button key="close" label="Close" onPress={guard(() => closePane($))} />
    </Box>
  )
}

type Chip = { key: string; label: string; chat: string; isActive: boolean }

// chips draws one wrapping row of buttons, each opening its chat.
function chips($: EngineInterface, { Box, Button, Text }: Ui, list: Chip[], empty: string) {
  const one = (c: Chip) => [
    <Button key={c.key} variant={c.isActive ? 'primary' : 'secondary'} label={c.label} onPress={guard(() => show($, c.chat))} />,
    <Text> </Text>,
  ]

  return <Box flexWrap="wrap">{list.length === 0 ? <Text dimColor>{empty}</Text> : list.flatMap(one)}</Box>
}

// switcher lists the everyone-chat, the rooms and DMs with their unread counts, then the peers that are online.
function switcher($: EngineInterface, ui: Ui, v: View) {
  const known = sortChats(v.roster?.chats ?? [])
  const names = [...new Set([allChat(v.roster), ...known.map(c => c.chat), v.chat])].slice(0, CHATS_SHOWN)
  const unread = (chat: string): number => known.find(c => c.chat === chat)?.unread ?? 0
  const rooms = names.map(c => ({ key: `chat:${c}`, label: `${c}${unread(c) ? ` ${unread(c)}` : ''}`, chat: c, isActive: c === v.chat }))
  const peers = onlinePeers(v.roster).filter(p => !names.includes(`@${p.name}`)).slice(0, PEERS_SHOWN)
    .map(p => ({ key: `peer:${p.name}`, label: `● ${p.name}`, chat: `@${p.name}`, isActive: false }))

  return <ui.Box flexDirection="column">{chips($, ui, rooms, '')}{chips($, ui, peers, 'no peers online')}</ui.Box>
}

function line({ Text }: Ui, m: HistoryMessage, v: View) {
  const family = familyOf(m.from)
  const pills = (m.files ?? []).map(f => ` [📎 ${plain(fileName(f.path), 40)}]`).join('')
  const mark = receipt(m, v.history?.self ?? '', v.history?.members)
  const room = Math.max(10, v.columns - m.from.length - pills.length - 10)

  return (
    <Text>
      <Text dimColor>{relTime(m.ts, v.nowMs).padStart(3)} </Text>
      <Text color={FAMILY_COLOR[family]} bold={family === 'owner' || m.unread === true}>{m.from}</Text>
      <Text> {clip(m.text, room)}</Text>
      <Text color="yellow">{pills}</Text>
      <Text dimColor>{mark ? ` ${mark}` : ''}</Text>
    </Text>
  )
}

function thread(ui: Ui, v: View) {
  const { Box, Text } = ui
  const shown = (v.history?.messages ?? []).slice(-v.rows)
  const empty = v.history === null ? 'loading…' : 'no messages yet'

  return <Box flexDirection="column">{shown.length === 0 ? <Text dimColor>{empty}</Text> : shown.map(m => line(ui, m, v))}</Box>
}

function composer($: EngineInterface, { Box, Input, Text }: Ui, v: View) {
  const held = v.files.length ? `📎 ${v.files.map(f => plain(fileName(f), 30)).join(', ')} · ` : ''
  const hint = `${held}${v.note || '/room #name · /dm @peer · /all msg · /attach path'}`

  return (
    <Box flexDirection="column">
      <Input
        key="compose"
        label={`${v.chat} ›`}
        placeholder="message"
        submitLabel="send"
        value={v.draft}
        autoFocus
        onInput={value => void guard(() => update($, draft, () => value))()}
        onSubmit={value => void guard(() => submit($, value))()}
      />
      <Text dimColor>{clip(hint, Math.max(20, v.columns))}</Text>
    </Box>
  )
}

async function body($: EngineInterface, ui: Ui, rows: number, columns: number) {
  const v: View = {
    roster: await read($, roster),
    history: await read($, history),
    chat: await current($),
    draft: await read($, draft),
    files: await read($, files),
    note: await read($, note),
    nowMs: await $.clock.now(),
    rows: Math.min(MAX_ROWS, Math.max(MIN_ROWS, rows - 6)),
    columns,
  }

  return <ui.Box flexDirection="column">{header($, ui, v)}{switcher($, ui, v)}{thread(ui, v)}{composer($, ui, v)}</ui.Box>
}

const start = async ($: EngineInterface): Promise<void> => {
  inFlight = false
  isAgain = false
  try {
    await $.command.register({ name: 'chat', description: 'Open or close the agent chat pane', argumentHint: '[#room|@peer]', immediate: true })
    await $.command.register({ name: 'room', description: 'Open the agent chat pane on a room', argumentHint: '[name]', immediate: true })
  } catch {
    // without the command the footer pill still opens the pane
  }
  $.clock.every(OPEN_MS, () => void tick($, false))
  void tick($, true)
}

// command is /chat: bare it toggles the pane; with '#room' or '@peer' it opens that chat.
const command = async ($: EngineInterface, args: string): Promise<{ text: string }> => {
  try {
    const arg = plain(args, 80)
    if (arg !== '' && !isChat(arg)) return { text: 'usage: /chat [#room|@peer]' }
    if (arg !== '') await show($, arg)
    const open = arg !== '' && (await read($, isOpen)) ? true : await flip($)

    return { text: open ? `agent chat open: ${await current($)}` : 'agent chat closed' }
  } catch {
    return { text: 'agent chat: could not open the pane' }
  }
}

// roomCommand is /room: bare toggles the pane; with a room name (with or without #) opens '#<name>'.
const roomCommand = async ($: EngineInterface, args: string): Promise<{ text: string }> => {
  const raw = plain(args, 80)
  if (raw === '') return command($, '')

  return command($, raw.startsWith('#') ? raw : `#${raw.replace(/^@/, '')}`)
}

// closed follows a close the person made from the pane's own mark or key.
const closed = async ($: EngineInterface, id: string): Promise<void> => {
  try {
    if (id !== PANE || !(await read($, isOpen))) return
    await update($, isOpen, () => false)
    await update($, isBand, () => false)
    await untouch($)
  } catch {
    // the pane closes either way
  }
}

// pill is the footer button: the unread count, highlighted when there is any.
async function pill($: EngineInterface, { Box, Button, Text }: Ui, rest: RenderChildren) {
  const unread = totalUnread(await read($, roster))
  const label = `chat (${unread}) ${(await read($, isOpen)) ? '▾' : '▸'}`
  const variant = unread > 0 ? 'primary' : 'secondary'

  return <Box><Button key="chat" action="app:cycleDiffBase" label={label} variant={variant} dimColor={unread === 0} onPress={guard(() => flip($))} /><Text> </Text>{rest}</Box>
}

export const register: Register = on => {
  on('session.start', async ($, e, next) => {
    await start($)

    return next(e)
  })

  on('command.run', { command: 'chat' }, ($, e) => command($, e.args))
  on('command.run', { command: 'room' }, ($, e) => roomCommand($, e.args))

  on('ui.close', async ($, e, next) => {
    await closed($, e.id)

    return next(e)
  })

  on('ui.render', { component: 'SessionMode' }, async ($, e, next) => {
    const rest = await next(e)

    return pill($, $.ui.resolve(e), rest).catch(() => rest)
  })

  on('ui.render', { component: 'Pane', requestId: PANE }, ($, e, next) =>
    body($, $.ui.resolve(e), e.viewport?.rows ?? 24, e.props.bodyColumns).catch(() => next(e)))

  on('ui.render', { component: 'AbovePrompt' }, async ($, e, next) => {
    const isShown = await Promise.all([read($, isOpen), read($, isBand)]).then(([open, band]) => open && band && !e.props.hasSurvey, () => false)

    return isShown ? body($, $.ui.resolve(e), e.props.maxRows, e.props.bodyColumns).catch(() => next(e)) : next(e)
  })
}
