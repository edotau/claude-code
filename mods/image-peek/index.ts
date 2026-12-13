// image-peek: while the caret sits on a pasted image's `[Image #N]` marker, show that image beside or above the
// prompt; the keyboard stays in the prompt. PNG files' paths put in the box in one edit (dragged files) each become
// a short `[IMG N]` token, previewed the same way, and the prompt is submitted with the path back in its place.
//
// The engine hands a pasted image's bytes only to a `prompt.submit` hook, so a draft's image is read from the
// clipboard once, on the prompt change that adds its marker; no timer runs. Readers: `osascript` on macOS,
// `wl-paste` (Wayland) or `xclip` (X11) on Linux, by argv. PNGs only, at most 8 per session, as files in one
// per-session temp directory that is removed when the mod is disposed; a start sweeps directories idle for a day.

import {
  disposeAll,
  errorText,
  type Host,
  type Mod,
  type Picture,
  type PromptBox,
  type PromptChange,
} from '../shared/host'

const MARKER = /\[Image #([1-9]\d{0,8})\]/g
// A dragged file lands as its absolute path: quoted, or bare with escaped spaces after a space or the start.
const PNG_PATH = /'(\/[^'\n]+\.png)'|"(\/[^"\n]+\.png)"|(?<=^|\s)(\/(?:\\.|[^\s'"\\])+\.png)/gi
const CACHE_LIMIT = 8
const MAX_BYTES = 32 * 1024 * 1024
const STALE_MS = 24 * 60 * 60 * 1000
const READ_TIMEOUT_MS = 3000
const ROOT_NAME = 'claude-image-peek'
const TOKEN = /\[IMG ([1-9]\d{0,5})\]/g
const PNG_SIGNATURE = [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a] as const

type Marker = { readonly id: number; readonly start: number; readonly end: number }
// `owned` is false for a file the person dragged in: it is shown where it lies and never removed.
type Shot = {
  readonly file: string
  readonly width: number
  readonly height: number
  readonly size: number
  readonly owned: boolean
}
type Key = number | string
// What a token stands for: the text as it was put in, which goes back at submit, and the file it names.
type Dragged = { readonly raw: string; readonly path: string }
type Entry = { readonly shot: Shot; readonly why?: undefined } | { readonly why: string; readonly shot?: undefined }
type Reader = { readonly argv: readonly string[]; readonly isHex: boolean }

type Peek = {
  readonly host: Host
  readonly reader: Reader | undefined
  readonly draws: boolean
  readonly root: string
  readonly entries: Map<Key, Entry>
  readonly dragged: Map<number, Dragged>
  readonly probing: Set<string>
  dir: string
  sessionId: string
  highest: number
  enabled: boolean
  latest: PromptBox
  shown: string
}

export const markersOf = (text: string): readonly Marker[] =>
  [...text.matchAll(MARKER)].map(m => ({ id: Number(m[1]), start: m.index ?? 0, end: (m.index ?? 0) + m[0].length }))

// Inside a marker, or just past its bracket, which is where the caret lands after a paste.
export const markerAt = (box: PromptBox): number | undefined =>
  markersOf(box.text).find(m => box.cursor >= m.start && box.cursor <= m.end)?.id

const unescaped = (path: string): string => path.replace(/\\(.)/g, '$1')

// The same file dragged again keeps its token.
const idFor = (dragged: Map<number, Dragged>, raw: string, path: string): number => {
  for (const [id, held] of dragged) if (held.raw === raw) return id
  dragged.set(dragged.size + 1, { raw, path })
  return dragged.size
}

// Swaps an edit that is PNG paths and nothing else (one file dragged in, or several) for a token each.
export const tokenFor = (dragged: Map<number, Dragged>, input: string): string | undefined => {
  if (input.replace(PNG_PATH, '').trim() !== '') return undefined
  const swap = (raw: string, a?: string, b?: string, c?: string): string =>
    `[IMG ${idFor(dragged, raw, a ?? b ?? unescaped(c ?? ''))}]`
  const out = input.replace(PNG_PATH, swap)
  return out === input ? undefined : out
}

export const expandTokens = (dragged: ReadonlyMap<number, Dragged>, text: string): string =>
  text.replace(TOKEN, (token, id: string) => dragged.get(Number(id))?.raw ?? token)

const tokenAt = (peek: Peek, box: PromptBox): string | undefined => {
  for (const m of box.text.matchAll(TOKEN)) {
    const start = m.index ?? 0
    if (box.cursor >= start && box.cursor <= start + m[0].length) return peek.dragged.get(Number(m[1]))?.path
  }
  return undefined
}

export const pathAt = (box: PromptBox): string | undefined => {
  for (const m of box.text.matchAll(PNG_PATH)) {
    const start = m.index ?? 0
    if (box.cursor < start || box.cursor > start + m[0].length) continue
    return m[1] ?? m[2] ?? unescaped(m[3] ?? '')
  }
  return undefined
}

const startsWith = (bytes: Uint8Array, prefix: readonly number[], at = 0): boolean =>
  prefix.every((value, i) => bytes[at + i] === value)

const nibble = (c: number): number =>
  c >= 0x30 && c <= 0x39 ? c - 0x30 : c >= 0x41 && c <= 0x46 ? c - 0x37 : c >= 0x61 && c <= 0x66 ? c - 0x57 : -1

// osascript answers `«data PNGf89504E47…»`: hex digits follow ASCII `PNGf` (0x50 0x4e 0x47 0x66).
export const fromAppleHex = (raw: Uint8Array): Uint8Array => {
  let at = -1
  for (let i = 0; i + 3 < raw.length; i++) {
    if (raw[i] === 0x50 && raw[i + 1] === 0x4e && raw[i + 2] === 0x47 && raw[i + 3] === 0x66) {
      at = i + 4
      break
    }
  }
  if (at < 0) return new Uint8Array(0)
  const out = new Uint8Array((raw.length - at) >> 1)
  let size = 0
  for (; at + 1 < raw.length; at += 2) {
    const hi = nibble(raw[at] ?? 0)
    const lo = nibble(raw[at + 1] ?? 0)
    if (hi < 0 || lo < 0) break
    out[size++] = (hi << 4) | lo
  }
  return out.subarray(0, size)
}

// IHDR is the first chunk: width and height are big-endian at bytes 16 and 20.
export const pngSize = (png: Uint8Array): { readonly width: number; readonly height: number } | undefined => {
  if (png.length < 24 || !startsWith(png, PNG_SIGNATURE)) return undefined
  const u32 = (i: number): number =>
    (png[i] ?? 0) * 0x1000000 + ((png[i + 1] ?? 0) << 16) + ((png[i + 2] ?? 0) << 8) + (png[i + 3] ?? 0)
  const width = u32(16)
  const height = u32(20)
  return width > 0 && height > 0 ? { width, height } : undefined
}

const readerOf = async (host: Host): Promise<Reader | undefined> => {
  const uname = await host.process.run(['uname', '-s'], { timeoutMs: READ_TIMEOUT_MS }).catch(() => undefined)
  const os = uname?.stdout.trim()
  if (os === 'Darwin') return { argv: ['osascript', '-e', 'the clipboard as «class PNGf»'], isHex: true }
  if (os !== 'Linux') return undefined
  if (await host.env.get('WAYLAND_DISPLAY')) {
    return { argv: ['wl-paste', '--no-newline', '--type', 'image/png'], isHex: false }
  }
  if (await host.env.get('DISPLAY')) {
    return { argv: ['xclip', '-selection', 'clipboard', '-target', 'image/png', '-out'], isHex: false }
  }
  return undefined
}

// Decided once: kitty and Ghostty draw Image elements; iTerm2 and others only when the person forces images on.
const drawsImages = async (host: Host): Promise<boolean> => {
  if ((await host.env.get('CLAUDE_CODE_FORCE_TERMINAL_IMAGES')) === '1') return true
  if ((await host.env.get('TERM_PROGRAM')) === 'ghostty') return true
  if (await host.env.get('GHOSTTY_RESOURCES_DIR')) return true
  if (await host.env.get('KITTY_WINDOW_ID')) return true
  return (await host.env.get('TERM')) === 'xterm-kitty'
}

const tempRoot = async (host: Host): Promise<string> => {
  const base = (await host.env.get('TMPDIR')) || (await host.env.get('XDG_RUNTIME_DIR')) || '/tmp'
  return `${base.replace(/\/+$/, '')}/${ROOT_NAME}`
}

const safeName = (id: string): string => (/^[A-Za-z0-9_-]{1,128}$/.test(id) ? id : 'session')

// Removes a directory's files, then the directory; a name that will not go is left for the next sweep.
const clearDir = async (host: Host, dir: string): Promise<void> => {
  for (const entry of await host.files.list(dir)) await host.files.remove(`${dir}/${entry.name}`).catch(() => undefined)
  await host.files.remove(dir).catch(() => undefined)
}

// A crashed session never removes its directory; one with no file touched for a day belongs to no live session.
const sweep = async (host: Host, root: string, own: string): Promise<void> => {
  const now = Date.now()
  for (const dir of await host.files.list(root)) {
    if (dir.kind !== 'dir' || dir.name === own) continue
    const files = await host.files.list(`${root}/${dir.name}`)
    if (files.some(f => now - f.mtimeMs < STALE_MS)) continue
    await clearDir(host, `${root}/${dir.name}`)
  }
}

const remember = (peek: Peek, id: Key, entry: Entry): void => {
  peek.entries.delete(id)
  peek.entries.set(id, entry)
  for (const [old, held] of peek.entries) {
    if (peek.entries.size <= CACHE_LIMIT) break
    peek.entries.delete(old)
    if (held.shot?.owned) void peek.host.files.remove(held.shot.file).catch(() => undefined)
  }
}

const grab = async (peek: Peek, id: number): Promise<Entry> => {
  if (!peek.reader) return { why: 'no clipboard reader on this platform' }
  const maxBytes = peek.reader.isHex ? MAX_BYTES * 2 + 64 : MAX_BYTES
  const ran = await peek.host.process.bytes(peek.reader.argv, { timeoutMs: READ_TIMEOUT_MS, maxBytes })
  if (ran.isCut) return { why: 'image over 32 MiB' }
  const png = peek.reader.isHex ? fromAppleHex(ran.bytes) : ran.bytes
  const size = pngSize(png)
  if (ran.exitCode !== 0 || !size) return { why: 'no PNG on the clipboard' }
  const file = `${peek.dir}/${id}.png`
  await peek.host.files.write(file, png)
  return { shot: { file, ...size, size: png.length, owned: true } }
}

const capture = async (peek: Peek, id: number): Promise<void> => {
  remember(peek, id, { why: 'reading the clipboard' })
  show(peek)
  try {
    remember(peek, id, await grab(peek, id))
  } catch (err) {
    remember(peek, id, { why: `clipboard read failed (${errorText(err)})` })
  }
}

// A file in the box is previewed in place: only its header is read, for the pixel size.
const probe = async (peek: Peek, path: string): Promise<void> => {
  if (peek.probing.has(path)) return
  peek.probing.add(path)
  remember(peek, path, { why: 'reading the file' })
  try {
    const head = ['head', '-c', '32', path]
    const ran = await peek.host.process.bytes(head, { timeoutMs: READ_TIMEOUT_MS, maxBytes: 64 }).catch(() => undefined)
    const size = ran?.exitCode === 0 ? pngSize(ran.bytes) : undefined
    const shot = size && { file: path, ...size, size: 0, owned: false }
    remember(peek, path, shot ? { shot } : { why: 'not a readable PNG file' })
  } finally {
    peek.probing.delete(path)
  }
}

const sizeText = (bytes: number): string =>
  bytes >= 1024 * 1024 ? `${(bytes / (1024 * 1024)).toFixed(1)} MiB` : `${Math.max(1, Math.round(bytes / 1024))} KiB`

export const pictureOf = (entry: Entry | undefined, title: string, draws: boolean, path?: string): Picture => {
  const picture = wordsOf(entry, title, draws)
  return path === undefined ? picture : { ...picture, detail: path }
}

const wordsOf = (entry: Entry | undefined, title: string, draws: boolean): Picture => {
  if (!entry) return { title, alt: `[${title}] not captured: pasted before this session`, width: 0, height: 0 }
  if (!entry.shot) return { title, alt: `[${title}] ${entry.why}`, width: 0, height: 0 }
  const { file, width, height, size } = entry.shot
  const alt = `[${title}] PNG ${width}x${height}${size > 0 ? `, ${sizeText(size)}` : ''}`
  return draws ? { title, alt, file, width, height } : { title, alt, width, height }
}

const show = (peek: Peek): void => {
  const id = peek.enabled ? markerAt(peek.latest) : undefined
  const path = peek.enabled && id === undefined ? (tokenAt(peek, peek.latest) ?? pathAt(peek.latest)) : undefined
  if (path !== undefined && !peek.entries.has(path) && !peek.probing.has(path)) {
    void probe(peek, path).then(() => show(peek))
  }
  const at = id ?? path
  const title = id !== undefined ? `Image #${id}` : (path?.split('/').pop() ?? '')
  const picture = at === undefined ? null : pictureOf(peek.entries.get(at), title, peek.draws, path)
  const key = picture === null ? '' : `${picture.alt}\n${picture.file ?? ''}\n${picture.detail ?? ''}`
  if (key === peek.shown) return
  peek.shown = key
  peek.host.ui.setPicture(picture)
}

// `/clear` starts a conversation whose markers count from 1 again; it is seen as a new session id.
const restartIfCleared = async (peek: Peek): Promise<void> => {
  const id = safeName(await peek.host.session.id())
  if (id === peek.sessionId) return
  const old = peek.dir
  peek.sessionId = id
  peek.dir = `${peek.root}/${id}`
  peek.entries.clear()
  peek.probing.clear()
  peek.highest = 0
  await clearDir(peek.host, old)
}

const onChange = (peek: Peek, change: PromptChange): void => {
  peek.latest = change
  if (change.by === 'clear') void restartIfCleared(peek).catch(() => undefined)
  const fresh = [...new Set(markersOf(change.text).map(m => m.id))].filter(id => id > peek.highest)
  peek.highest = Math.max(peek.highest, ...fresh)
  const one = fresh.length === 1 && (change.by === 'person' || change.by === 'engine') ? fresh[0] : undefined
  const why = fresh.length > 1 ? 'two or more images in one change: paste one at a time' : 'recalled, not pasted here'
  for (const id of fresh) if (id !== one) remember(peek, id, { why })
  if (one !== undefined && !peek.enabled) remember(peek, one, { why: 'pasted while image-peek was off' })
  if (one === undefined || !peek.enabled) return show(peek)
  void capture(peek, one).then(() => show(peek))
}

const toggle = (peek: Peek, args: string): string => {
  const word = args.trim()
  if (word !== '' && word !== 'on' && word !== 'off') return 'usage: /image-peek [on|off]'
  if (word !== '') peek.enabled = word === 'on'
  show(peek)
  return `image-peek is ${peek.enabled ? 'on' : 'off'}: put the caret on an [Image #N] marker to preview it`
}

const imagePeek: Mod = async host => {
  const root = await tempRoot(host)
  const sessionId = safeName(await host.session.id())
  const [reader, draws, latest] = await Promise.all([readerOf(host), drawsImages(host), host.prompt.read()])
  const peek: Peek = {
    host, reader, draws, root, latest, sessionId,
    dir: `${root}/${sessionId}`,
    entries: new Map(),
    dragged: new Map(),
    probing: new Set(),
    highest: Math.max(0, ...markersOf(latest.text).map(m => m.id)),
    enabled: true,
    shown: '',
  }
  void sweep(host, root, sessionId).catch(() => undefined)
  const watch = host.prompt.watch(change => onChange(peek, change))
  const swap = host.prompt.onInput(input => (peek.enabled ? tokenFor(peek.dragged, input) : undefined))
  const expand = host.prompt.onSubmit(text => expandTokens(peek.dragged, text))
  const command = host.commands.register(
    { name: 'image-peek', description: 'Preview pasted images at the caret', argumentHint: '[on|off]' },
    async args => ({ text: toggle(peek, args) }),
  )
  const cleanup = { dispose: () => void clearDir(host, peek.dir).catch(() => undefined) }
  const hide = { dispose: () => host.ui.setPicture(null) }
  return disposeAll([cleanup, command, watch, swap, expand, hide])
}

export default imagePeek
