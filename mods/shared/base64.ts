// Standard padded base64 for byte buffers. The ES2022 lib the mods type-check against has no Uint8Array.fromBase64.

const ALPHABET = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/'
const DECODE_TABLE = new Int16Array(128).fill(-1)
for (let i = 0; i < ALPHABET.length; i++) DECODE_TABLE[ALPHABET.charCodeAt(i)] = i

export const encodeBase64 = (bytes: Uint8Array): string => {
  const len = bytes.length
  if (len === 0) return ''
  const out = new Array<string>(Math.ceil(len / 3) * 4)
  let o = 0
  for (let i = 0; i < len; i += 3) {
    const a = bytes[i] ?? 0
    const b = bytes[i + 1] ?? 0
    const c = bytes[i + 2] ?? 0
    const word = (a << 16) | (b << 8) | c
    out[o++] = ALPHABET[(word >> 18) & 63] ?? ''
    out[o++] = ALPHABET[(word >> 12) & 63] ?? ''
    out[o++] = i + 1 < len ? (ALPHABET[(word >> 6) & 63] ?? '') : '='
    out[o++] = i + 2 < len ? (ALPHABET[word & 63] ?? '') : '='
  }
  return out.join('')
}

// Padding resets each chunk's carry bits so concatenated padded chunks decode independently; other noise is skipped.
export const decodeBase64 = (text: string): Uint8Array => {
  const out = new Uint8Array(Math.floor((text.length * 3) / 4))
  let size = 0
  let word = 0
  let bits = 0
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i)
    if (code === 0x3d) {
      bits = 0
      word = 0
      continue
    }
    if (code >= 128) continue
    const value = DECODE_TABLE[code] ?? -1
    if (value < 0) continue
    word = ((word << 6) | value) & 0xffffff
    bits += 6
    if (bits >= 8) {
      bits -= 8
      out[size++] = (word >> bits) & 0xff
    }
  }
  return out.subarray(0, size)
}

export const joinBytes = (parts: readonly Uint8Array[]): Uint8Array => {
  let total = 0
  for (let i = 0; i < parts.length; i++) total += parts[i]?.length ?? 0
  const out = new Uint8Array(total)
  let at = 0
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i]
    if (part === undefined) continue
    out.set(part, at)
    at += part.length
  }
  return out
}
