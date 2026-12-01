export type ChatSummary = {
  chat: string
  kind: 'room' | 'dm'
  unread: number
  total: number
  members?: string[]
  last_seq: number
  last_ts: number
  last_from: string
  last_text: string
}
export type PeerInfo = {
  name: string
  kind: 'claude' | 'vendor'
  online: boolean
  status?: string
  room?: string
  model?: string
  cwd?: string
  pid?: number
  dispatch_id?: string
}
export type Roster = { self: string; chats: ChatSummary[]; peers: PeerInfo[] }
export type Attachment = { path: string; copy: string }
export type HistoryMessage = {
  schema: number
  seq: number
  ts: number
  from: string
  text: string
  files?: Attachment[]
  read_by?: string[]
  unread?: boolean
}
export type History = { chat: string; self: string; members?: string[]; messages: HistoryMessage[] }

declare module 'claude-code' {
  interface PluginState {
    'agents-chat': {
      roster: Roster | null
      history: History | null
      active: string
      isOpen: boolean
      isBand: boolean
      isSupported: boolean
      draft: string
      files: string[]
      note: string
      polledAt: number
    }
  }
}
