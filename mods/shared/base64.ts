// Standard padded base64 for byte buffers. The ES2022 lib the mods type-check against has no Uint8Array.fromBase64.

const ALPHABET = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/'
const INDEX = new Map([...ALPHABET].map((ch, i) => [ch, i]))

export const encodeBase64 = (bytes: Uint8Array): string => {
  const out: string[] = []
  for (let i = 0; i < bytes.length; i += 3) {
    const a = bytes[i] ?? 0
    const b = bytes[i + 1] ?? 0
    const c = bytes[i + 2] ?? 0
    const word = (a << 16) | (b << 8) | c
    out.push(
      ALPHABET[(word >> 18) & 63] ?? '',
      ALPHABET[(word >> 12) & 63] ?? '',
      i + 1 < bytes.length ? (ALPHABET[(word >> 6) & 63] ?? '') : '=',
      i + 2 < bytes.length ? (ALPHABET[word & 63] ?? '') : '=',
    )
  }
  return out.join('')
}

// Characters outside the alphabet (padding, newlines) are skipped, so a wrapped or padded text decodes whole.
export const decodeBase64 = (text: string): Uint8Array => {
  const out = new Uint8Array(Math.floor((text.length * 3) / 4))
  let size = 0
  let word = 0
  let bits = 0
  for (const ch of text) {
    const value = INDEX.get(ch)
    if (value === undefined) continue
    word = ((word << 6) | value) & 0xffffff
    bits += 6
    if (bits >= 8) {
      bits -= 8
      out[size++] = (word >> bits) & 0xff
    }
  }
  return out.slice(0, size)
}

export const joinBytes = (parts: readonly Uint8Array[]): Uint8Array => {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0))
  let at = 0
  for (const part of parts) {
    out.set(part, at)
    at += part.length
  }
  return out
}
