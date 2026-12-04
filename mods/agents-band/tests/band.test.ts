import { describe, expect, mock, test } from 'claude-code/testing'
import type { On } from 'claude-code'

import { plain } from '../hooks/text'

const leg = { id: 'a1', type: 'claude', description: 'sonnet: fix the parser', status: 'running', files: ['internal/a/x.go', 'internal/b/x.go', 'c.go', 'd.go', 'e.go', 'f.go', 'g.go'] }
const disp = { id: 'd1', agent: 'codex', route: 'databricks:dev', duration: '1m', status: 'running', lastSignal: '2026-11-18T10:00:00Z', task: 'review', note: 'halfway\nthere' }
const tree = (extra: object = {}) => JSON.stringify({ sessions: [{ subagents: [{ ...leg, dispatches: [disp] }] }], ...extra })
const PROPS = { hasSurvey: false, isWorking: false, maxRows: 20, bodyColumns: 80 } as never

type Call = { argv: readonly string[] }

type Reply = { exitCode: number; stdout: string; stderr?: string }

// world stubs the layers beneath the plugin; `reply` answers each tree call, possibly late.
function world(on: On, reply: (n: number) => Reply | Promise<Reply>) {
  const calls: Call[] = []
  on('process.run', async (_$, e) => {
    calls.push({ argv: e.argv })
    const r = await reply(calls.length)

    return { value: { exitCode: r.exitCode, stdout: r.stdout, stderr: r.stderr ?? '', isStdoutTruncated: false, isStderrTruncated: false } }
  })
  on('agent.list', async () => ({ value: [] }))
  on('command.register', async () => ({ value: {} as never }))
  on('session.start', async (_$, e) => ({ cwd: e.cwd }))

  return calls
}

const start = ($: any) => $.session.start({ cwd: '/r', surface: 'terminal', isInteractive: true })
const texts = async (ui: any) => (await ui.findAll({ type: 'Text' })).map((t: any) => t.text as string)
// open mounts the rows, which show by default while anything runs.
const open = async ($: any) => $.ui.mount({ plugin: 'agents-band', surface: 'terminal', component: 'AbovePrompt', props: PROPS })

describe('agents-band', () => {
  test('renders held files and a note once a leaf row is expanded', async ($, on) => {
    const calls = world(on, () => ({ exitCode: 0, stdout: tree({ free: ['internal/a/y.go'] }) }))
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    expect(calls[0]!.argv).toContain('--files')
    const ui = await open($)
    const rows = await ui.findAll({ type: 'Button' })
    expect(rows.map((r: any) => r.props.label as string).some((l: string) => l.includes('7f') && l.includes('✎'))).toBe(true)
    await ui.press({ key: 'leg:d1' })
    const lines = await texts(ui)
    expect(lines.some((l: string) => l.includes('files: a/x.go b/x.go c.go d.go e.go (+2)'))).toBe(true)
    expect(lines.some((l: string) => l.includes('note: halfway there'))).toBe(true)
    await ui.press({ key: 'free' })
    expect((await texts(ui)).some((l: string) => l.includes('y.go'))).toBe(true)
  })

  test('falls back to the plain call when the binary has no --files, without an error', async ($, on) => {
    const plain = JSON.stringify({ sessions: [{ subagents: [{ ...leg, files: undefined }] }] })
    const calls = world(on, n => (n === 1 ? { exitCode: 2, stdout: '', stderr: 'flag provided but not defined: -files' } : { exitCode: 0, stdout: plain }))
    const clock = mock.clock(on)
    await start($)
    await clock.advance(5000)
    expect(calls.map(c => c.argv.includes('--files'))).toEqual([true, false])
    const ui = await open($)
    const lines = (await texts(ui)).join('\n')
    expect(lines).not.toContain('stale')
    expect(lines).toContain('fix the parser')
  })

  test('missing fields draw today\'s rows', async ($, on) => {
    world(on, () => ({ exitCode: 0, stdout: JSON.stringify({ sessions: [{ subagents: [{ type: 'claude', description: 'sonnet: plain', status: 'running' }] }] }) }))
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    const ui = await open($)
    expect((await texts(ui)).some((l: string) => l.includes('plain'))).toBe(true)
    expect(await ui.findAll({ type: 'Button' })).toHaveLength(0)
  })

  test('a failed call keeps the last good state and marks it stale', async ($, on) => {
    const calls = world(on, n => (n === 1 ? { exitCode: 0, stdout: tree() } : { exitCode: 1, stdout: '' }))
    const clock = mock.clock(on)
    await start($)
    await clock.advance(5000)
    expect(calls).toHaveLength(2)
    const ui = await open($)
    const lines = await texts(ui)
    expect(lines.some((l: string) => l.includes('stale 5s'))).toBe(true)
    expect((await ui.findAll({ type: 'Button' })).length).toBeGreaterThan(0)
  })

  test('idle polls every 30 s and returns to 5 s when a leaf appears', async ($, on) => {
    const idle = JSON.stringify({ sessions: [] })
    let live = false
    const calls = world(on, () => ({ exitCode: 0, stdout: live ? tree() : idle }))
    const clock = mock.clock(on)
    await start($)
    await clock.advance(60000)
    expect(calls).toHaveLength(3)
    live = true
    await clock.advance(30000)
    expect(calls).toHaveLength(4)
    await clock.advance(15000)
    expect(calls).toHaveLength(7)
  })

  test('a tick during a running call does not start another', async ($, on) => {
    let release: () => void = () => {}
    const gate = new Promise<void>(r => (release = r))
    const calls = world(on, async () => {
      await gate

      return { exitCode: 0, stdout: tree() }
    })
    const clock = mock.clock(on)
    void start($)
    await clock.advance(20000)
    expect(calls).toHaveLength(1)
    release()
    await clock.settle()
    await clock.advance(5000)
    expect(calls).toHaveLength(2)
  })

  test('hostile text from the tree is drawn as plain capped text', async ($, on) => {
    const evil = `red\x1b[31m \x1b]0;pwned\x07nul\x00 bidi\u202Eevil ${'x'.repeat(5000)}`
    const hostile = { ...disp, note: evil, agent: `co\x1b[2Jdex`, task: 'review' }
    const stdout = JSON.stringify({ sessions: [{ notes: [evil], subagents: [{ ...leg, description: `sonnet: ${evil}`, files: [`a/\x1b[1mb.go`], dispatches: [hostile] }] }] })
    world(on, () => ({ exitCode: 0, stdout }))
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    const ui = await open($)
    await ui.press({ key: 'leg:d1' })
    await ui.press({ key: 'notes' })
    const drawn = [...(await texts(ui)), ...(await ui.findAll({ type: 'Button' })).map((b: any) => b.props.label as string)]
    const all = drawn.join('\n')
    expect(all).toContain('note: red')
    expect(all).toContain('codex')
    expect(all).not.toMatch(/[\u0000-\u0009\u000b-\u001f\u007f-\u009f\u202a-\u202e\u2066-\u2069]/)
    expect(all).not.toContain('pwned')
    expect(Math.max(...drawn.map((l: string) => l.length))).toBeLessThanOrEqual(80)
  })

  test('the cap never splits a surrogate pair', () => {
    const cut = plain(`${'a'.repeat(9)}😀tail`, 10)
    expect(cut).not.toMatch(/[\ud800-\udbff](?![\udc00-\udfff])|(?<![\ud800-\udbff])[\udc00-\udfff]/)
    expect(cut).toBe(`${'a'.repeat(9)}😀`)
  })

  test('a row that disappears drops its expanded key', async ($, on) => {
    let live = true
    world(on, () => ({ exitCode: 0, stdout: live ? tree() : JSON.stringify({ sessions: [] }) }))
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    const ui = await open($)
    await ui.press({ key: 'leg:d1' })
    live = false
    await clock.advance(5000)
    live = true
    await clock.advance(5000)
    expect((await texts(ui)).some((l: string) => l.includes('note: halfway there'))).toBe(false)
  })

  test('a press handler survives a failing state write', async ($, on) => {
    let broken = false
    on('state.set', async (_$, e, next) => {
      if (broken) throw new Error('write failed')

      return next(e)
    })
    world(on, () => ({ exitCode: 0, stdout: tree() }))
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    const ui = await open($)
    broken = true
    await ui.press({ key: 'leg:d1' })
    await clock.settle()
    expect((await ui.findAll({ type: 'Button' })).length).toBeGreaterThan(0)
  })
})
