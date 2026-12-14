// statusline: live zero-I/O status line renderer for Claude Code (`user:short-path | full-model-id · ctx bar | +A -D`).
//
// Performance contract:
// - `ui.render` (`StatusLine`) runs purely in memory with O(1) frame memoization; it never spawns a process or touches disk.
// - Live token usage, window size, and rate limits stream in-process via `session.measure` / `$.session.usage()` (0 API tokens).
// - Git diff velocity and routed billing/hold limits refresh via `claude-code statusline --format json` (schema 1) only once
//   at session start and coalesced after file/shell mutations (`Write`, `Edit`, `MultiEdit`, `NotebookEdit`, `Bash`) or `cwd` moves.

import {
  bool,
  disposeAll,
  num,
  runDocument,
  str,
  type Disposable,
  type Host,
  type JsonObject,
  type Mod,
  type SessionMetrics,
  type StatusLineFrame,
} from '../shared/host'

const SNAPSHOT_SCHEMAS = [1] as const
const PROBE_TIMEOUT_MS = 1_500
const PROBE_DEBOUNCE_MS = 1_200
const CC_MARGIN = 4
const BAR_CELLS = 10
const BODY_LIFT = 0.35
const SEP_PATH = ' | '
const SEP_MINOR = ' · '
const SGR_RESET = '\x1b[0m'
const USER_GREEN = '\x1b[01;32m'

const MUTATING_TOOLS: ReadonlySet<string> = new Set(['Write', 'Edit', 'MultiEdit', 'NotebookEdit', 'Bash'])

type ColorMode = 'none' | '256' | 'truecolor'
type CellKind = 'ramp' | 'sep' | 'filled' | 'empty'
type Break = { readonly at: number; readonly len: number }

const KIND_RAMP = 0
const KIND_SEP = 1
const KIND_FILLED = 2
const KIND_EMPTY = 3

const kindCode = (kind: CellKind): number =>
  kind === 'ramp' ? KIND_RAMP : kind === 'sep' ? KIND_SEP : kind === 'filled' ? KIND_FILLED : KIND_EMPTY

// Extensible body segment seam so future UI widgets can join the statusline without touching gradient or wrap math.
export type StatusSegment = {
  readonly key: string
  readonly push: (buf: CellBuffer) => void
}

export type StatusLineState = {
  user: string
  home: string
  cwd: string
  rawModel: string
  routedProfile: string
  modelPrefix: string
  wireOverride: string
  probedModel: string
  probedForRaw: string
  hasContext: boolean
  usedTokens: number
  windowTokens: number
  contextPct: number
  sevenDayPct: number | undefined
  sevenDayResetsAt: string | undefined
  probedLimits: string
  adds: number
  dels: number
  baseKind: string
  colorMode: ColorMode
  extraSegments: readonly StatusSegment[]
}

// Packed 24-bit RGB (0xRRGGBB) avoids per-character tuple allocations during hot statusline renders.
const GEMINI_RAMP_RGB: readonly number[] = [0x4796e4, 0x847ace, 0xc3677f, 0xff6b9d]
const TONE_ADD_RGB = 0x1f9d57
const TONE_DEL_RGB = 0xd63a3a
const TONE_DIM_RGB = 0x8a7e90
const TONE_PUNCT_RGB = 0x6b6b78
const WHITE_RGB = 0xffffff

const clampPct = (n: number): number => Math.min(Math.max(n, 0), 100)

// Formats path as `~/<middle-dots>/<base>` (or `/<middle-dots>/<base>`), one middle dot (·) per hidden directory level.
export const shortPath = (rawPath: string, rawHome: string): string => {
  const p = normalizePath(rawPath.trim())
  if (p === '' || p === '.') return '~'
  const h = normalizePath(rawHome.trim())
  if (h !== '' && h !== '/') {
    if (p === h) return '~'
    if (p.startsWith(`${h}/`)) return formatRelLevels('~/', p.slice(h.length + 1))
  }
  if (p === '/') return '/'
  if (p.startsWith('/')) return formatRelLevels('/', p.slice(1))
  return formatRelLevels('', p)
}

const normalizePath = (p: string): string => {
  if (p === '') return ''
  const collapsed = p.replace(/\/+/g, '/')
  return collapsed.length > 1 && collapsed.endsWith('/') ? collapsed.slice(0, -1) : collapsed
}

const formatRelLevels = (rootPrefix: string, rel: string): string => {
  const parts = rel.split('/').filter(s => s !== '' && s !== '.')
  const base = parts[parts.length - 1]
  if (base === undefined) return rootPrefix === '' ? '~' : rootPrefix
  if (parts.length <= 1) return `${rootPrefix}${base}`
  return `${rootPrefix}${'·'.repeat(parts.length - 1)}/${base}`
}

// Extracts `/p/<profile>` from a loopback proxy base URL; '' when unrouted.
export const parseRoutedProfile = (baseUrl: string): string => {
  const trimmed = baseUrl.trim()
  if (trimmed === '') return ''
  const m = /^https?:\/\/(?:127\.0\.0\.1|localhost)(?::\d+)?\/p\/([^/?#]+)/i.exec(trimmed)
  return m?.[1] ?? ''
}

export const defaultPrefixForProfile = (profile: string): string => {
  if (profile === '') return ''
  if (profile.startsWith('gw-') || profile === 'ai-gateway') return 'system.ai.'
  if (profile === 'dev' || profile === 'qa' || profile === 'prod' || profile.startsWith('digitalbtd-')) {
    return 'databricks-'
  }
  return ''
}

// Resolves the full served model id without rendering profile or provider badges.
export const resolveServedModel = (
  rawModel: string,
  wireOverride: string,
  modelPrefix: string,
  probedModel: string,
  probedForRaw: string,
): string => {
  let id = rawModel.trim().replace(/\[1m\]$/i, '')
  if (id.includes(' · ')) id = (id.split(' · ')[0] ?? id).trim()
  id = id.replace(/ \(1M context\)$/i, '').trim()
  if (wireOverride !== '' && (id === '' || normalizeModelKey(id) === normalizeModelKey(stripServedPrefix(wireOverride)))) {
    return wireOverride
  }
  if (id === '') return probedModel
  if (id.startsWith('databricks-') || id.startsWith('system.ai.')) return id
  if (probedModel !== '' && probedForRaw === id) return probedModel
  return modelPrefix !== '' ? `${modelPrefix}${id}` : id
}

const stripServedPrefix = (id: string): string =>
  id.startsWith('databricks-') ? id.slice('databricks-'.length) : id.startsWith('system.ai.') ? id.slice('system.ai.'.length) : id

const normalizeModelKey = (id: string): string => id.replace(/\./g, '-').toLowerCase()

// Formats <1k exact, 1k..9.9k with one decimal, 10k..999k as whole k, and >=1M with one decimal.
export const formatTokens = (n: number): string => {
  const v = Math.max(Math.round(n), 0)
  if (v < 1_000) return String(v)
  if (v < 9_950) {
    const tenths = Math.floor((v + 50) / 100)
    return tenths % 10 === 0 ? `${tenths / 10}k` : `${Math.floor(tenths / 10)}.${tenths % 10}k`
  }
  const k = Math.floor((v + 500) / 1_000)
  if (k < 1_000) return `${k}k`
  return `${Math.round(v / 100_000) / 10}M`
}

const liveLimitsText = (st: StatusLineState): string => {
  if (st.probedLimits !== '' && (st.probedLimits.includes('failover') || st.probedLimits.includes('held'))) {
    return st.probedLimits
  }
  if (st.sevenDayPct !== undefined) {
    if (st.sevenDayResetsAt !== undefined) {
      const resetMs = Date.parse(st.sevenDayResetsAt)
      if (Number.isFinite(resetMs) && resetMs <= Date.now()) return ''
    }
    const used = clampPct(Math.round(st.sevenDayPct))
    return `7d:${clampPct(100 - used)}%`
  }
  return st.probedLimits
}

class CellBuffer {
  readonly chars: string[] = []
  readonly kinds: number[] = []
  readonly brks: Break[] = []
  body = 0

  push(text: string, kind: CellKind): void {
    const code = kindCode(kind)
    for (const ch of text) {
      this.chars.push(ch)
      this.kinds.push(code)
    }
  }

  pushSep(text: string): void {
    const at = this.chars.length
    for (const ch of text) {
      this.chars.push(ch)
      this.kinds.push(ch === '|' || ch === '│' ? KIND_SEP : KIND_RAMP)
    }
    this.brks.push({ at, len: this.chars.length - at })
  }
}

const buildCells = (path: string, model: string, st: StatusLineState, limits: string): CellBuffer => {
  const b = new CellBuffer()
  b.push(path, 'ramp')
  b.pushSep(SEP_PATH)
  b.body = b.chars.length

  let count = 0
  if (model !== '') {
    b.push(model, 'ramp')
    count++
  }
  if (st.hasContext && st.windowTokens > 0) {
    if (count > 0) b.pushSep(SEP_MINOR)
    const pct = clampPct(Math.round(st.contextPct))
    const filled = Math.floor((clampPct(Math.floor(st.contextPct + 0.5)) * BAR_CELLS + 50) / 100)
    b.push('ctx ', 'ramp')
    b.push('━'.repeat(filled), 'filled')
    b.push('─'.repeat(BAR_CELLS - filled), 'empty')
    b.push(` ${pct}%`, 'ramp')
    b.pushSep(SEP_MINOR)
    b.push(`${formatTokens(st.usedTokens)}/${formatTokens(st.windowTokens)}`, 'ramp')
    if (limits !== '') {
      b.pushSep(' ')
      b.push(limits, 'ramp')
    }
    count++
  }
  for (const extra of st.extraSegments) {
    if (count > 0) b.pushSep(SEP_MINOR)
    extra.push(b)
    count++
  }
  return b
}

const mixRgb = (a: number, b: number, w: number): number => {
  const ar = (a >> 16) & 0xff
  const ag = (a >> 8) & 0xff
  const ab = a & 0xff
  const r = Math.round(ar + (((b >> 16) & 0xff) - ar) * w)
  const g = Math.round(ag + (((b >> 8) & 0xff) - ag) * w)
  const bl = Math.round(ab + ((b & 0xff) - ab) * w)
  return (r << 16) | (g << 8) | bl
}

const gradAtRgb = (stops: readonly number[], frac: number): number => {
  const first = stops[0]
  if (first === undefined) return 0x9696a0
  if (stops.length === 1) return first
  const t = Math.min(Math.max(frac * 100, 0), 100)
  const step = 100 / (stops.length - 1)
  const k = Math.min(Math.floor(t / step), stops.length - 2)
  const x = Math.min(Math.max((t - k * step) / step, 0), 1)
  return mixRgb(stops[k] ?? first, stops[k + 1] ?? first, x * x * (3 - 2 * x))
}

const brightRgb = (c: number): number => {
  const r = (c >> 16) & 0xff
  const g = (c >> 8) & 0xff
  const b = c & 0xff
  const top = Math.max(r, g, b)
  if (top === 0) return c
  const half = Math.floor(top / 2)
  return (
    (Math.floor((r * 255 + half) / top) << 16) |
    (Math.floor((g * 255 + half) / top) << 8) |
    Math.floor((b * 255 + half) / top)
  )
}

const to256Rgb = (c: number): number => {
  const r = (c >> 16) & 0xff
  const g = (c >> 8) & 0xff
  const b = c & 0xff
  if (Math.abs(r - g) < 10 && Math.abs(g - b) < 10) {
    if (r < 8) return 16
    if (r > 248) return 231
    return 232 + Math.min(Math.round((r - 8) / 10), 23)
  }
  const q = (v: number): number => (v < 48 ? 0 : v < 115 ? 1 : Math.floor((v - 35) / 40))
  return 16 + 36 * q(r) + 6 * q(g) + q(b)
}

type SpanStyle = { codeKey: number; bold: boolean; active: boolean }

const transitionSgr = (mode: ColorMode, c: number, bold: boolean, cur: SpanStyle): string => {
  if (mode === 'none') return ''
  const codeKey = mode === 'truecolor' ? c : to256Rgb(c)
  if (cur.active && cur.bold === bold && cur.codeKey === codeKey) return ''
  const weight = bold && (!cur.active || !cur.bold) ? '1;' : !bold && cur.active && cur.bold ? '22;' : ''
  const fg =
    mode === 'truecolor' ? `38;2;${(c >> 16) & 0xff};${(c >> 8) & 0xff};${c & 0xff}` : `38;5;${codeKey}`
  cur.codeKey = codeKey
  cur.bold = bold
  cur.active = true
  return `\x1b[${weight}${fg}m`
}

const paintSpan = (mode: ColorMode, c: number, text: string, bold: boolean): string => {
  if (mode === 'none') return text
  const cur: SpanStyle = { codeKey: -1, bold: false, active: false }
  return `${transitionSgr(mode, c, bold, cur)}${text}${SGR_RESET}`
}

const BODY_DIM_RGB = mixRgb(TONE_DIM_RGB, WHITE_RGB, BODY_LIFT)

export const renderStatusLine = (st: StatusLineState, columns: number): string => {
  const width = columns > CC_MARGIN ? columns - CC_MARGIN : 0
  const path = shortPath(st.cwd, st.home)
  const model = resolveServedModel(st.rawModel, st.wireOverride, st.modelPrefix, st.probedModel, st.probedForRaw)
  const limits = liveLimitsText(st)
  const buf = buildCells(path, model, st, limits)
  const mode = st.colorMode

  const out: string[] =
    mode === 'none' ? [st.user, ':'] : [USER_GREEN, st.user, SGR_RESET, paintSpan(mode, TONE_PUNCT_RGB, ':', false)]
  let col = 1
  for (const _ of st.user) col++
  const len = buf.chars.length
  const total = Math.max(len - 1, 1)
  let nextBrk = 0
  const cur: SpanStyle = { codeKey: -1, bold: false, active: false }

  for (let i = 0; i < len; ) {
    const brk = buf.brks[nextBrk]
    if (brk !== undefined && brk.at === i) {
      nextBrk++
      const end = buf.brks[nextBrk]?.at ?? len
      if (width > 0 && col > 0 && col + end - brk.at > width) {
        if (cur.active) {
          out.push(SGR_RESET)
          cur.active = false
        }
        out.push('\n')
        col = 0
        i = brk.at + brk.len
        continue
      }
    }
    const ch = buf.chars[i]
    if (ch === undefined) break
    const kind = buf.kinds[i] ?? KIND_RAMP
    let tone = gradAtRgb(GEMINI_RAMP_RGB, i / total)
    let dim = TONE_DIM_RGB
    if (i >= buf.body) {
      tone = brightRgb(tone)
      dim = BODY_DIM_RGB
    }
    if (kind === KIND_SEP || kind === KIND_EMPTY) {
      out.push(transitionSgr(mode, dim, false, cur), ch)
    } else if (kind === KIND_FILLED) {
      out.push(transitionSgr(mode, tone, false, cur), ch)
    } else {
      out.push(transitionSgr(mode, tone, true, cur), ch)
    }
    col++
    i++
  }
  if (cur.active) out.push(SGR_RESET)

  if (st.adds === 0 && st.dels === 0) return out.join('')
  const velParts: string[] = []
  let velLen = 0
  if (st.adds !== 0) {
    const t = `+${st.adds}`
    velParts.push(paintSpan(mode, TONE_ADD_RGB, t, false))
    velLen += t.length
  }
  if (st.dels !== 0) {
    if (velLen > 0) velLen += 1
    const t = `-${st.dels}`
    velParts.push(paintSpan(mode, TONE_DEL_RGB, t, false))
    velLen += t.length
  }
  let vel = velParts.join(' ')
  if (st.baseKind !== '') {
    const suffix = `·${st.baseKind}`
    vel += paintSpan(mode, TONE_DIM_RGB, suffix, false)
    for (const _ of suffix) velLen++
  }
  if (width > 0 && col + SEP_PATH.length + velLen > width) {
    out.push('\n')
  } else {
    out.push(paintSpan(mode, TONE_DIM_RGB, SEP_PATH, false))
  }
  out.push(vel)
  return out.join('')
}

const applyMetrics = (st: StatusLineState, m: SessionMetrics): boolean => {
  const prevWin = st.windowTokens
  const prevUsed = st.usedTokens
  const prevPct = st.contextPct
  const prevHas = st.hasContext
  const prev7d = st.sevenDayPct
  const prevReset = st.sevenDayResetsAt

  if (m.contextWindow > 0) {
    st.windowTokens = m.contextWindow
    st.hasContext = true
  }
  if (m.contextTokens !== undefined) {
    st.usedTokens = Math.max(m.contextTokens, 0)
    st.contextPct = st.windowTokens > 0 ? clampPct((st.usedTokens * 100) / st.windowTokens) : clampPct(m.contextPercent ?? 0)
    st.hasContext = st.windowTokens > 0
  } else if (m.contextPercent !== undefined) {
    st.contextPct = clampPct(m.contextPercent)
    st.usedTokens = st.windowTokens > 0 ? Math.round((st.contextPct * st.windowTokens) / 100) : 0
    if (m.contextPercent > 0) st.hasContext = true
  } else if (m.contextWindow > 0) {
    st.usedTokens = 0
    st.contextPct = 0
  }
  st.sevenDayPct = m.sevenDayPercent
  st.sevenDayResetsAt = m.sevenDayResetsAt

  return (
    st.windowTokens !== prevWin ||
    st.usedTokens !== prevUsed ||
    st.contextPct !== prevPct ||
    st.hasContext !== prevHas ||
    st.sevenDayPct !== prev7d ||
    st.sevenDayResetsAt !== prevReset
  )
}

const applyProbeDoc = (st: StatusLineState, doc: JsonObject, rawModelAtProbe: string): boolean => {
  const prefix = str(doc['model_prefix'], st.modelPrefix)
  const probedModel = str(doc['model'])
  const limits = str(doc['limits'])
  const adds = num(doc['adds'])
  const dels = num(doc['dels'])
  const baseKind = str(doc['base_kind'])

  const changed =
    prefix !== st.modelPrefix ||
    probedModel !== st.probedModel ||
    rawModelAtProbe !== st.probedForRaw ||
    limits !== st.probedLimits ||
    adds !== st.adds ||
    dels !== st.dels ||
    baseKind !== st.baseKind

  st.modelPrefix = prefix
  st.probedModel = probedModel
  st.probedForRaw = rawModelAtProbe
  st.probedLimits = limits
  st.adds = adds
  st.dels = dels
  st.baseKind = baseKind
  if (!st.hasContext && bool(doc['has_context'])) {
    st.hasContext = true
    st.windowTokens = num(doc['window_tokens'])
    st.usedTokens = num(doc['used_tokens'])
    st.contextPct = num(doc['context_pct'])
    return true
  }
  return changed
}

const detectColorMode = (noColor: string | undefined, colorTerm: string | undefined): ColorMode => {
  if (noColor !== undefined && noColor !== '') return 'none'
  const ct = (colorTerm ?? '').toLowerCase()
  return ct.includes('truecolor') || ct.includes('24bit') ? 'truecolor' : '256'
}

const statuslineMod: Mod = async (host: Host): Promise<Disposable> => {
  const [user, logname, home, noColor, colorTerm, anthropicUrl, agyUrl, wireModel, initial] = await Promise.all([
    host.env.get('USER'),
    host.env.get('LOGNAME'),
    host.env.get('HOME'),
    host.env.get('NO_COLOR'),
    host.env.get('COLORTERM'),
    host.env.get('ANTHROPIC_BASE_URL'),
    host.env.get('AGY_LLM_GATEWAY_URL'),
    host.env.get('COPILOT_PROVIDER_WIRE_MODEL'),
    host.session.snapshot(),
  ])

  const routedProfile = parseRoutedProfile(anthropicUrl ?? agyUrl ?? '')
  const state: StatusLineState = {
    user: (user && user !== '' ? user : logname && logname !== '' ? logname : 'user'),
    home: home ?? '',
    cwd: initial.cwd,
    rawModel: initial.model,
    routedProfile,
    modelPrefix: defaultPrefixForProfile(routedProfile),
    wireOverride: (wireModel ?? '').trim(),
    probedModel: '',
    probedForRaw: '',
    hasContext: false,
    usedTokens: 0,
    windowTokens: 0,
    contextPct: 0,
    sevenDayPct: undefined,
    sevenDayResetsAt: undefined,
    probedLimits: '',
    adds: 0,
    dels: 0,
    baseKind: '',
    colorMode: detectColorMode(noColor, colorTerm),
    extraSegments: [],
  }
  applyMetrics(state, initial.metrics)

  // Memoize rendered output by state version + column width so idle terminal redraws cost zero allocations.
  let version = 1
  let cachedVersion = -1
  let cachedCols = -1
  let cachedLine = ''
  let disposed = false

  const bump = (): void => {
    if (disposed) return
    version++
    host.ui.invalidateStatusLine()
  }

  const render = (frame: StatusLineFrame): string => {
    if (cachedVersion === version && cachedCols === frame.columns) return cachedLine
    cachedLine = renderStatusLine(state, frame.columns)
    cachedVersion = version
    cachedCols = frame.columns
    return cachedLine
  }

  // Coalesced single-flight background probe for git velocity (+adds -dels) and routed quota holds; zero idle timers.
  let probeInFlight = false
  let probePending = false
  let repoDirty = false
  let lastProbeAt = 0
  let debounceTimer: Disposable | null = null

  const clearDebounce = (): void => {
    debounceTimer?.dispose()
    debounceTimer = null
  }

  const scheduleDelayedProbe = (delayMs: number): void => {
    if (disposed || debounceTimer !== null) return
    debounceTimer = host.timers.after(Math.max(50, delayMs), () => {
      debounceTimer = null
      if (!disposed && (repoDirty || probePending)) {
        repoDirty = false
        probePending = false
        void runProbe(true)
      }
    })
  }

  const runProbe = async (includeGit: boolean): Promise<void> => {
    if (disposed) return
    if (probeInFlight) {
      if (includeGit) probePending = true
      return
    }
    const elapsed = Date.now() - lastProbeAt
    if (includeGit && lastProbeAt > 0 && elapsed < PROBE_DEBOUNCE_MS) {
      probePending = true
      scheduleDelayedProbe(PROBE_DEBOUNCE_MS - elapsed)
      return
    }
    clearDebounce()
    probeInFlight = true
    lastProbeAt = Date.now()
    const rawAtCall = state.rawModel
    const cwdAtCall = state.cwd
    const args = includeGit ? ['statusline', '--format', 'json'] : ['statusline', '--no-git', '--format', 'json']
    const stdin = JSON.stringify({ cwd: cwdAtCall, workspace: { current_dir: cwdAtCall }, model: { id: rawAtCall } })
    try {
      const res = await runDocument(host, args, SNAPSHOT_SCHEMAS, { stdin, timeoutMs: PROBE_TIMEOUT_MS })
      if (!disposed && res.ok && applyProbeDoc(state, res.value, rawAtCall)) {
        bump()
      }
    } catch {
      // Keep the last snapshot when environment resolution or the probe rejects.
    } finally {
      probeInFlight = false
      if (probePending && !disposed) {
        probePending = false
        const wait = PROBE_DEBOUNCE_MS - (Date.now() - lastProbeAt)
        if (wait <= 0) void runProbe(true)
        else scheduleDelayedProbe(wait)
      }
    }
  }

  const syncSession = async (): Promise<void> => {
    if (disposed) return
    const snap = await host.session.snapshot().catch(() => null)
    if (snap === null || disposed) return
    const cwdMoved = snap.cwd !== '' && snap.cwd !== state.cwd
    const modelMoved = snap.model !== state.rawModel
    if (cwdMoved) state.cwd = snap.cwd
    if (modelMoved) state.rawModel = snap.model
    const metricsMoved = applyMetrics(state, snap.metrics)
    if (cwdMoved || modelMoved || metricsMoved) bump()
    if (cwdMoved || repoDirty) {
      repoDirty = false
      void runProbe(true)
    } else if (modelMoved && state.routedProfile !== '') {
      void runProbe(false)
    }
  }

  const items: Disposable[] = [
    host.ui.setStatusLine(render),
    host.session.onMeasure(metrics => {
      if (applyMetrics(state, metrics)) bump()
    }),
    host.session.onStateChange(() => void syncSession()),
    host.tools.watch(call => {
      if (!MUTATING_TOOLS.has(call.name)) return
      return () => {
        repoDirty = true
        if (call.name === 'Bash') void syncSession()
        else {
          repoDirty = false
          void runProbe(true)
        }
      }
    }),
    {
      dispose: () => {
        disposed = true
        clearDebounce()
      },
    },
  ]

  // Seed git velocity and routed prefix asynchronously so frame 1 paints without waiting on git.
  void runProbe(true)
  return disposeAll(items)
}

export default statuslineMod
