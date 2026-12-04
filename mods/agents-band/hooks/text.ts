export const WIDTH = 80

export const CAP = 200

// OSC and CSI sequences, then other two-byte escapes; control, C1 and bidi override characters are dropped after.
const ESCAPES = /\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)?|\u001b\[[0-?]*[ -/]*[@-~]?|\u001b[@-Z\\-_]?/g
const CONTROLS = /[\u0000-\u001f\u007f-\u009f\u202a-\u202e\u2066-\u2069]/g

// plain makes untrusted JSON text safe to store and draw: no escapes or controls, one line, capped.
export const plain = (v: unknown, max = CAP): string => {
  if (typeof v !== 'string') return ''
  const s = v.replace(ESCAPES, '').replace(/\s+/g, ' ').replace(CONTROLS, '').trim()

  return s.length <= max ? s : Array.from(s).slice(0, max).join('')
}

export const strings = (v: unknown): string[] => (Array.isArray(v) ? v.map(x => plain(x)).filter(x => x !== '') : [])

export const clip = (s: string): string => (s.length > WIDTH ? `${s.slice(0, WIDTH - 1)}…` : s)

// line puts right at the band's right edge after left, clipping left so both fit (the native task-row shape).
export const line = (left: string, right: string): string => {
  const room = WIDTH - right.length - 1
  if (room < 8) return clip(`${left} ${right}`)
  const l = left.length > room ? `${left.slice(0, room - 1)}…` : left

  return `${l.padEnd(room)} ${right}`
}

export const age = (ms: number): string => {
  const s = Math.max(0, Math.round(ms / 1000))

  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m${s % 60}s`
}

// shorten maps each path to its shortest trailing segments that no other path in the set shares.
export const shorten = (paths: string[]): Map<string, string> => {
  const uniq = [...new Set(paths)]
  const tail = (p: string, n: number): string => p.split('/').slice(-n).join('/')
  const out = new Map<string, string>()
  for (const p of uniq) {
    let n = 1
    while (n < p.split('/').length && uniq.some(o => o !== p && tail(o, n) === tail(p, n))) n++
    out.set(p, tail(p, n))
  }

  return out
}

// pack joins names into lines no wider than the band.
export const pack = (names: string[]): string[] => {
  const lines: string[] = []
  for (const n of names) {
    const last = lines.length - 1
    if (last >= 0 && lines[last]!.length + 1 + n.length <= WIDTH - 6) lines[last] += ` ${n}`
    else lines.push(n)
  }

  return lines
}


// wrap breaks text into at most max lines of width columns, ending the last with … when text runs past it.
export const wrap = (text: string, width: number, max: number): string[] => {
  const out: string[] = []
  let cur = ''
  for (let word of text.split(' ')) {
    if (cur && cur.length + 1 + word.length > width) {
      out.push(cur)
      cur = ''
    }
    while (word.length > width) {
      if (cur) out.push(cur)
      cur = ''
      out.push(word.slice(0, width))
      word = word.slice(width)
    }
    cur = cur ? `${cur} ${word}` : word
  }
  if (cur) out.push(cur)
  if (out.length <= max) return out
  const kept = out.slice(0, max)
  kept[max - 1] = `${kept[max - 1]!.slice(0, width - 1)}…`

  return kept
}
