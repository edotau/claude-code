// agents-chat: read peer messages through `claude-code agents msg --from <agent> --format json` and send them with
// `--to <target> --text <text>` added; the flags keep a text that starts with a dash from parsing as a flag.
//
//   /chat                     read new messages addressed to this agent (and its rooms)
//   /chat @name|#room <text>  send <text>
//
// The agent name is CLAUDE_CODE_AGENT when set, else the host session ID.

import {
  arr,
  disposeAll,
  isObject,
  num,
  runDocument,
  str,
  type Host,
  type JsonObject,
  type Mod,
  type Result,
} from '../shared/host'

// Message records are coordination schema 2; schema 1 documents are still read.
const MSG_SCHEMAS = [1, 2] as const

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
  return named && named.trim() !== '' ? named.trim() : host.session.id()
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
  const args = ['agents', 'msg', '--from', from, '--to', to, '--text', text, '--format', 'json']
  const doc = await runDocument(host, args, MSG_SCHEMAS)
  return doc.ok ? { ok: true, value: messagesOf(doc.value) } : doc
}

const agentsChat: Mod = host => {
  const command = host.commands.register(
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
      const sent = await sendMessage(host, from, request.value.to, request.value.text)
      if (!sent.ok) return { text: `chat: ${sent.error}` }
      const seq = sent.value[0]?.seq
      return { text: seq !== undefined ? `chat: sent ${seq}` : 'chat: sent' }
    },
  )
  return disposeAll([command])
}

export default agentsChat
