// agents-chat: peer messaging (`/chat`) and interactive live terminal panel (`/chatroom`) backed by
// `claude-code chatroom` (`--all --follow --format json` for live streaming, `--to` / `--text` for sending).
//
//   /chat                     read unread messages addressed to this agent
//   /chat @name|#room <text>  send <text>
//   /chatroom                 open the live Chatroom panel (all channels, default send -> #general)
//   /chatroom #room|@name     open the live Chatroom panel focused on #room or @name
//   /chatroom #room <text>    post <text> to #room (or @name)
//   /chatroom close           close the live Chatroom panel

import {
  arr,
  cliBinary,
  disposeAll,
  isObject,
  num,
  runDocument,
  str,
  type ChatroomLine,
  type Host,
  type JsonObject,
  type Mod,
  type Result,
  type StreamHandle,
} from '../shared/host'

// Message records are coordination schema 2; schema 1 documents are still read.
const MSG_SCHEMAS = [1, 2] as const
const MAX_BUFFERED_MSGS = 200
const KNOWN_AGENTS: ReadonlySet<string> = new Set(['claude', 'gemini', 'codex', 'copilot', 'opencode', 'owner'])

export type ChatMessage = {
  readonly seq: number
  readonly at: string
  readonly from: string
  readonly to: string
  readonly type: string
  readonly text: string
  readonly files: readonly string[]
}

const messageOf = (value: unknown): ChatMessage | null => {
  if (!isObject(value)) return null
  const text = str(value['text'])
  const from = str(value['from'])
  if (from === '') return null
  return {
    seq: num(value['seq']),
    at: str(value['at']),
    from,
    to: str(value['to']),
    type: str(value['type']),
    text,
    files: arr(value['files'])
      .map(f => (isObject(f) ? str(f['name']) || str(f['path']) : ''))
      .filter(f => f !== ''),
  }
}

// A read returns `{schema, messages: [...]}`; a send returns the stored message itself. Both are accepted.
export const messagesOf = (doc: JsonObject): readonly ChatMessage[] => {
  const list = Array.isArray(doc['messages']) ? arr(doc['messages']) : [doc]
  return list
    .map(messageOf)
    .filter((m): m is ChatMessage => m !== null)
    .sort((a, b) => a.seq - b.seq)
}

export const formatMessage = (m: ChatMessage): string => {
  const to = m.to ? ` → ${m.to}` : ''
  const files = m.files.length > 0 ? ` [${m.files.join(', ')}]` : ''
  return `${m.seq} ${m.from}${to}: ${m.text}${files}`
}

export type ChatRequest = { readonly kind: 'read' } | { readonly kind: 'send'; readonly to: string; readonly text: string }

// Parse the /chat argument: empty reads; `@name text` or `#room text` sends; anything else is refused.
export const parseRequest = (args: string): Result<ChatRequest> => {
  const trimmed = args.trim()
  if (trimmed === '') return { ok: true, value: { kind: 'read' } }
  const match = /^([@#][\w.-]+)\s+([\s\S]+)$/.exec(trimmed)
  if (!match || match[1] === undefined || match[2] === undefined) {
    return { ok: false, error: 'usage: /chat  |  /chat @name <text>  |  /chat #room <text>' }
  }
  return { ok: true, value: { kind: 'send', to: match[1], text: match[2].trim() } }
}

export const agentName = async (host: Host): Promise<string> => {
  const named = await host.env.get('CLAUDE_CODE_AGENT')
  return named && named.trim() !== '' ? named.trim() : 'claude'
}

export const readMessages = async (host: Host, from: string): Promise<Result<readonly ChatMessage[]>> => {
  const doc = await runDocument(host, ['agents', 'msg', '--from', from, '--format', 'json'], MSG_SCHEMAS)
  return doc.ok ? { ok: true, value: messagesOf(doc.value) } : doc
}

export const sendMessage = async (
  host: Host,
  from: string,
  to: string,
  text: string,
): Promise<Result<readonly ChatMessage[]>> => {
  const args = ['chatroom', '--from', from, '--to', to, '--text', text, '--format', 'json']
  const doc = await runDocument(host, args, MSG_SCHEMAS)
  return doc.ok ? { ok: true, value: messagesOf(doc.value) } : doc
}

const normalizeTarget = (raw: string): string => {
  const t = raw.trim()
  if (t === '' || t === '*' || t.toLowerCase() === 'all') return ''
  if (t.startsWith('@') || t.startsWith('#')) return t
  const lower = t.toLowerCase()
  return KNOWN_AGENTS.has(lower) ? `@${lower}` : `#${t}`
}

const clockOf = (iso: string): string => {
  const parsed = Date.parse(iso)
  if (!Number.isFinite(parsed)) return '--:--'
  const d = new Date(parsed)
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`
}

const cleanHandle = (s: string): string => s.trim().replace(/^[@#]+/, '').toLowerCase()

const matchesFilter = (m: ChatMessage, target: string): boolean => {
  if (target === '') return true
  const want = cleanHandle(target)
  if (target.startsWith('#')) return cleanHandle(m.to) === want || (want === 'general' && m.to === '')
  return cleanHandle(m.to) === want || cleanHandle(m.from) === want
}

const oneLine = (text: string): string => text.replace(/\s+/g, ' ').trim()

const roomsFrom = (msgs: readonly ChatMessage[], active: string): readonly string[] => {
  const seen = new Set<string>(['all', '#general'])
  if (active !== '') seen.add(active)
  for (let i = msgs.length - 1; i >= 0 && seen.size < 6; i--) {
    const m = msgs[i]
    if (!m) continue
    if (m.to.startsWith('#')) seen.add(m.to)
    else if (m.to.startsWith('@')) seen.add(m.to)
    if (m.from !== '') seen.add(`@${cleanHandle(m.from)}`)
  }
  return [...seen]
}

const toLine = (m: ChatMessage): ChatroomLine => ({
  seq: m.seq,
  clock: clockOf(m.at),
  from: m.from,
  to: m.to || '#general',
  text: oneLine(m.text),
})

type ChatroomAction =
  | { readonly kind: 'close' }
  | { readonly kind: 'open'; readonly target: string }
  | { readonly kind: 'send'; readonly to: string; readonly text: string }

const parseChatroomArgs = (args: string): ChatroomAction => {
  const trimmed = args.trim()
  if (trimmed === '') return { kind: 'open', target: '' }
  if (trimmed.toLowerCase() === 'close') return { kind: 'close' }
  const sendMatch = /^([@#][\w.-]+)\s+([\s\S]+)$/.exec(trimmed)
  if (sendMatch && sendMatch[1] !== undefined && sendMatch[2] !== undefined) {
    return { kind: 'send', to: sendMatch[1], text: sendMatch[2].trim() }
  }
  if (/^[@#]?[\w.-]+$/.test(trimmed)) return { kind: 'open', target: normalizeTarget(trimmed) }
  return { kind: 'send', to: '#general', text: trimmed }
}

const agentsChat: Mod = host => {
  const bySeq = new Map<number, ChatMessage>()
  let target = ''
  let isOpen = false
  let statusText: string | undefined
  let stream: StreamHandle | null = null
  let startingStream = false
  let renderQueued = false

  const sortedMessages = (): readonly ChatMessage[] => [...bySeq.values()].sort((a, b) => a.seq - b.seq)

  const ingest = (m: ChatMessage): void => {
    bySeq.set(m.seq, m)
    if (bySeq.size > MAX_BUFFERED_MSGS) {
      let oldest = Infinity
      for (const seq of bySeq.keys()) if (seq < oldest) oldest = seq
      if (oldest !== Infinity) bySeq.delete(oldest)
    }
  }

  const stopStream = (): void => {
    const active = stream
    stream = null
    active?.cancel()
  }

  const closePanel = (): void => {
    isOpen = false
    statusText = undefined
    stopStream()
    host.ui.setChatroom(null)
  }

  const renderPanel = (focus: boolean): void => {
    if (!isOpen) return
    const all = sortedMessages()
    const visible = all.filter(m => matchesFilter(m, target)).map(toLine)
    host.ui.setChatroom({
      title: target === '' ? 'Chatroom · all' : `Chatroom · ${target}`,
      target,
      rooms: roomsFrom(all, target),
      lines: visible,
      ...(statusText !== undefined ? { status: statusText } : {}),
      ...(focus ? { focus: true } : {}),
      onSend: raw => void handlePanelInput(raw),
      onSelectTarget: next => {
        target = next
        statusText = undefined
        renderPanel(false)
      },
      onClose: closePanel,
    })
  }

  const scheduleRender = (): void => {
    if (renderQueued || !isOpen) return
    renderQueued = true
    void Promise.resolve().then(() => {
      renderQueued = false
      if (isOpen) renderPanel(false)
    })
  }

  const startStream = async (): Promise<void> => {
    if (stream !== null || startingStream || !isOpen) return
    startingStream = true
    try {
      const bin = await cliBinary(host)
      if (!isOpen || stream !== null) return
      const handle = host.process.stream([bin, 'chatroom', '--all', '--follow', '--limit', '80', '--format', 'json'])
      stream = handle
      void (async () => {
        try {
          for await (const line of handle.lines) {
            if (stream !== handle) break
            const trimmed = line.trim()
            if (trimmed === '') continue
            try {
              const msg = messageOf(JSON.parse(trimmed))
              if (msg !== null) {
                ingest(msg)
                scheduleRender()
              }
            } catch {
              // Ignore malformed JSONL lines so a single bad line never stalls the stream.
            }
          }
        } finally {
          if (stream === handle) stream = null
        }
      })()
    } finally {
      startingStream = false
    }
  }

  const postAndRefresh = async (to: string, text: string): Promise<Result<readonly ChatMessage[]>> => {
    const from = await agentName(host)
    const sent = await sendMessage(host, from, to, text)
    if (sent.ok) {
      for (const m of sent.value) ingest(m)
      statusText = undefined
    } else {
      statusText = `send failed: ${sent.error}`
    }
    if (isOpen) renderPanel(false)
    return sent
  }

  const handlePanelInput = async (raw: string): Promise<void> => {
    const trimmed = raw.trim()
    if (trimmed === '/close' || trimmed === 'close') {
      closePanel()
      return
    }
    if (trimmed === '/all') {
      target = ''
      statusText = undefined
      renderPanel(false)
      return
    }
    const roomSwitch = /^\/room\s+(\S+)$/.exec(trimmed)
    if (roomSwitch && roomSwitch[1] !== undefined) {
      target = normalizeTarget(roomSwitch[1])
      statusText = undefined
      renderPanel(false)
      return
    }
    const directed = /^([@#][\w.-]+)\s+([\s\S]+)$/.exec(trimmed)
    const to = directed?.[1] ?? (target || '#general')
    const body = directed?.[2]?.trim() ?? trimmed
    await postAndRefresh(to, body)
  }

  const chatCmd = host.commands.register(
    { name: 'chat', description: 'Read or send agent peer messages', argumentHint: '[@name|#room <text>]' },
    async args => {
      const request = parseRequest(args)
      if (!request.ok) return { text: request.error }
      const from = await agentName(host)
      if (request.value.kind === 'read') {
        const got = await readMessages(host, from)
        if (!got.ok) return { text: `chat: ${got.error}` }
        return { text: got.value.length > 0 ? got.value.map(formatMessage).join('\n') : 'chat: no new messages' }
      }
      const sent = await postAndRefresh(request.value.to, request.value.text)
      if (!sent.ok) return { text: `chat: ${sent.error}` }
      const seq = sent.value[0]?.seq
      return { text: seq !== undefined ? `chat: sent ${seq}` : 'chat: sent' }
    },
  )

  const chatroomCmd = host.commands.register(
    {
      name: 'chatroom',
      description: 'Open live agent chatroom terminal panel or send/read messages',
      argumentHint: '[#room|@name [text] | close]',
    },
    async args => {
      const action = parseChatroomArgs(args)
      if (action.kind === 'close') {
        closePanel()
        return { text: 'chatroom: closed' }
      }
      if (action.kind === 'send') {
        const sent = await postAndRefresh(action.to, action.text)
        if (!sent.ok) return { text: `chatroom: ${sent.error}` }
        const seq = sent.value[0]?.seq
        return { text: seq !== undefined ? `chatroom: sent #${seq} -> ${action.to}` : `chatroom: sent -> ${action.to}` }
      }
      target = action.target
      isOpen = true
      statusText = undefined
      await startStream()
      renderPanel(true)
      return { text: target === '' ? 'chatroom: opened panel (all channels · default #general)' : `chatroom: opened ${target}` }
    },
  )

  return disposeAll([chatCmd, chatroomCmd, { dispose: closePanel }])
}

export default agentsChat
