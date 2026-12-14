type Body = (...args: never[]) => unknown

// One registered test; `engine` marks a body that takes `($, on)` and so needs the engine this kit does not imitate.
export type Case = { readonly name: string; readonly body: Body; readonly engine: boolean }

// Every test the loaded files registered, in order; tests/run.mjs (the stand-in's only loader) runs them.
export const cases: Case[] = []
const scope: string[] = []

const show = (v: unknown): string => (v === undefined ? 'undefined' : JSON.stringify(v))

// Structural equality as toEqual means it: same own keys and values, arrays in order; no Node types needed here.
const equal = (a: unknown, b: unknown): boolean => {
  if (Object.is(a, b)) return true
  if (typeof a !== 'object' || typeof b !== 'object' || a === null || b === null) return false
  if (Array.isArray(a) !== Array.isArray(b)) return false
  const ka = Object.keys(a)
  const kb = Object.keys(b)
  const ra = a as Record<string, unknown>
  const rb = b as Record<string, unknown>
  return ka.length === kb.length && ka.every(k => Object.hasOwn(rb, k) && equal(ra[k], rb[k]))
}
const fail = (message: string): never => {
  throw new Error(message)
}

export const describe = (name: string, body: () => void): void => {
  scope.push(name)
  try {
    body()
  } finally {
    scope.pop()
  }
}

export const test = (name: string, body: Body): void => {
  cases.push({ name: [...scope, name].join(' › '), body, engine: body.length > 0 })
}

export const expect = (actual: unknown) => ({
  toBe: (want: unknown): void => {
    if (!Object.is(actual, want)) fail(`expected ${show(actual)} to be ${show(want)}`)
  },
  toEqual: (want: unknown): void => {
    if (!equal(actual, want)) fail(`expected ${show(actual)} to equal ${show(want)}`)
  },
  toBeUndefined: (): void => {
    if (actual !== undefined) fail(`expected ${show(actual)} to be undefined`)
  },
  toHaveLength: (want: number): void => {
    const got = (actual as { readonly length?: unknown } | null | undefined)?.length
    if (got !== want) fail(`expected length ${want}, got ${show(got)} for ${show(actual)}`)
  },
  toContain: (item: unknown): void => {
    const has =
      (typeof actual === 'string' && typeof item === 'string' && actual.includes(item)) ||
      (Array.isArray(actual) && actual.includes(item))
    if (!has) fail(`expected ${show(actual)} to contain ${show(item)}`)
  },
})

const engineOnly = (what: string) => (): never => fail(`mock.${what} needs the engine runner (claude plugin test)`)

// The engine's mocks belong to engine-driven tests, which run.mjs skips; reaching one here is a kit misuse.
export const mock = { env: engineOnly('env'), store: engineOnly('store'), clock: engineOnly('clock') }
