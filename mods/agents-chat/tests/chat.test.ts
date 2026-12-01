import { describe, expect, mock, test } from 'claude-code/testing'
import type { On } from 'claude-code'

const NOW = 1_800_000_000
const ROSTER = JSON.stringify({
  self: 'claude-1',
  chats: [
    { chat: '#all', kind: 'room', unread: 0, total: 2, last_seq: 2, last_ts: NOW, last_from: 'codex', last_text: 'hi' },
    { chat: '#design', kind: 'room', unread: 3, total: 9, last_seq: 9, last_ts: NOW, last_from: 'gemini', last_text: 'x' },
  ],
  peers: [
    { name: 'codex', kind: 'vendor', online: true, status: 'answering', room: '#design' },
    { name: 'copilot', kind: 'vendor', online: false },
  ],
})
const history = (chat: string) => JSON.stringify({ chat, self: 'claude-1', members: ['claude-1', 'codex'], messages: [
  { schema: 1, seq: 1, ts: NOW, from: 'codex', text: `hello from ${chat} \u001b[31mred`, files: [{ path: '/tmp/report.md', copy: 'c' }] },
  { schema: 1, seq: 2, ts: NOW, from: 'claude-1', text: 'on it', read_by: ['codex'] },
] })
const PANE = { plugin: 'agents-chat', surface: 'terminal', component: 'Pane', requestId: 'agents-chat', props: { title: 'Agent Chat', isFocused: true, bodyColumns: 80, placement: 'dock', scroll: { offset: 0, bodyRows: 30 }, view: {} } } as const
const BAND = { plugin: 'agents-chat', surface: 'terminal', component: 'AbovePrompt', props: { hasSurvey: false, isWorking: false, maxRows: 20, bodyColumns: 80 } } as never

type Call = { argv: readonly string[]; stdin?: string }
type World = { isOld?: boolean; isPlaced?: boolean }

// world stands for the engine and the binary beneath the mod; an old binary knows neither --roster nor --history.
function world(on: On, w: World = {}) {
  const calls: Call[] = []
  const writes: string[] = []
  on('process.run', async (_$, e) => {
    calls.push({ argv: e.argv, stdin: e.init?.stdin })
    const isRead = e.argv.includes('--roster') || e.argv.includes('--history')
    const stdout = e.argv.includes('--roster') ? ROSTER : e.argv.includes('--history') ? history(e.argv.at(-1)!) : ''
    const value = w.isOld && isRead ? { exitCode: 2, stdout: '', stderr: 'flag provided but not defined: -roster' } : { exitCode: 0, stdout, stderr: '' }

    return { value: { ...value, isStdoutTruncated: false, isStderrTruncated: false } }
  })
  on('fs.write', async (_$, e) => {
    writes.push(e.path)

    return { value: undefined }
  })
  on('env.get', async (_$, e) => ({ value: e.name === 'HOME' ? '/home/u' : undefined }))
  on('command.register', async () => ({ value: {} as never }))
  on('ui.open', async () => ({ value: w.isPlaced === false ? { isPlaced: false, reason: 'narrow' } : { isPlaced: true } }) as never)
  on('ui.close', async () => ({ value: undefined }))
  on('session.start', async (_$, e) => ({ cwd: e.cwd }))

  return { calls, writes, sends: () => calls.filter(c => !c.argv.includes('--roster') && !c.argv.includes('--history') && c.argv[0] === 'claude-code') }
}

const chat = ($: any, args?: string) => $.command.run({ command: 'chat', ...(args === undefined ? {} : { args }) })
const room = ($: any, args?: string) => $.command.run({ command: 'room', ...(args === undefined ? {} : { args }) })
const start = ($: any) => $.session.start({ cwd: '/r', surface: 'terminal', isInteractive: true })
const texts = async (ui: any) => (await ui.findAll({ type: 'Text' })).map((t: any) => t.text as string).join('\n')
const labels = async (ui: any) => (await ui.findAll({ type: 'Button' })).map((b: any) => b.props.label as string)

describe('agents-chat', () => {
  test('/chat opens the pane with the thread, rooms, peers and the panel marker', async ($, on) => {
    const w = world(on)
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    expect((await chat($)).text).toContain('open: #all')
    await clock.settle()
    const ui = await $.ui.mount(PANE)
    const drawn = await texts(ui)
    expect(drawn).toContain('hello from #all red')
    expect(drawn).toContain('report.md')
    expect(drawn).toContain('✓✓')
    expect(drawn).not.toMatch(/\u001b/)
    expect(await labels(ui)).toEqual(expect.arrayContaining(['#all', '#design 3', '● codex', 'Refresh', 'Close']))
    expect(await labels(ui)).not.toContain('● copilot')
    expect(w.writes).toContain('/home/u/.claude/state/harness/msgs/.panel-active')
    expect((await chat($)).text).toBe('agent chat closed')
    expect(w.calls.some(c => c.argv[0] === 'rm' && c.argv.at(-1) === '/home/u/.claude/state/harness/msgs/.panel-active')).toBe(true)
  })

  test('the composer sends on stdin, clears itself and switches chats by command and by button', async ($, on) => {
    const w = world(on)
    const clock = mock.clock(on)
    await start($)
    await chat($)
    await clock.settle()
    const ui = await $.ui.mount(PANE)
    await $.ui.input({ plugin: 'agents-chat', key: 'compose', text: '-draft', kind: 'change' })
    expect((await ui.find({ type: 'Input' }))?.props.value).toBe('-draft')
    await $.ui.input({ plugin: 'agents-chat', key: 'compose', text: '-draft' })
    await clock.settle()
    expect(w.sends().at(-1)).toEqual({ argv: ['claude-code', 'agents', 'msg', '--ask', '#all', '-'], stdin: '-draft' })
    expect((await ui.find({ type: 'Input' }))?.props.value).toBe('')
    await $.ui.input({ plugin: 'agents-chat', key: 'compose', text: '/attach ~/a.md' })
    await $.ui.input({ plugin: 'agents-chat', key: 'compose', text: '/dm @codex see this' })
    await clock.settle()
    expect(w.sends().at(-1)).toEqual({ argv: ['claude-code', 'agents', 'msg', '--file', '/home/u/a.md', '@codex', '-'], stdin: 'see this' })
    expect(await texts(ui)).toContain('hello from @codex')
    await ui.press({ key: 'chat:#design' })
    await clock.settle()
    expect(await texts(ui)).toContain('hello from #design')
  })

  test('the pane polls every 3 s while open and the roster every 15 s when closed', async ($, on) => {
    const w = world(on)
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    const rosters = () => w.calls.filter(c => c.argv.includes('--roster')).length
    await clock.advance(30000)
    expect(rosters()).toBe(3)
    expect(w.calls.some(c => c.argv.includes('--history'))).toBe(false)
    await chat($)
    await clock.settle()
    const before = rosters()
    await clock.advance(9000)
    expect(rosters()).toBe(before + 3)
  })

  test('an old binary degrades to a note: no throw, no further reads, sending still works', async ($, on) => {
    const w = world(on, { isOld: true })
    const clock = mock.clock(on)
    await start($)
    await chat($)
    await clock.advance(9000)
    expect(w.calls.filter(c => c.argv.includes('--roster'))).toHaveLength(1)
    const ui = await $.ui.mount(PANE)
    expect(await texts(ui)).toContain('need a newer claude-code')
    await $.ui.input({ plugin: 'agents-chat', key: 'compose', text: 'still here' })
    await clock.settle()
    expect(w.sends().at(-1)?.stdin).toBe('still here')
  })

  test('with no pane seat the chat is drawn above the prompt, and the footer pill counts unread', async ($, on) => {
    world(on, { isPlaced: false })
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    const closed = await $.ui.mount(BAND)
    expect(await closed.findAll({ type: 'Input' })).toHaveLength(0)
    await closed.unmount()
    await chat($, '#design')
    await clock.settle()
    const band = await $.ui.mount(BAND)
    expect(await texts(band)).toContain('hello from #design')
    expect(await band.findAll({ type: 'Input' })).toHaveLength(1)
    const footer = await $.ui.mount({ plugin: 'agents-chat', surface: 'terminal', component: 'SessionMode', props: { modes: [] } })
    expect(await labels(footer)).toContain('chat (3) ▾')
  })

  test('/room opens #name, shows answering peers in header, and binds the footer pill action', async ($, on) => {
    world(on)
    const clock = mock.clock(on)
    await start($)
    await clock.settle()
    expect((await room($, 'design')).text).toContain('open: #design')
    await clock.settle()
    const ui = await $.ui.mount(PANE)
    expect(await texts(ui)).toContain('answering: codex')
    const footer = await $.ui.mount({ plugin: 'agents-chat', surface: 'terminal', component: 'SessionMode', props: { modes: [] } })
    const btn = await footer.find({ type: 'Button', key: 'chat' })
    expect(btn?.props.action).toBe('app:cycleDiffBase')
  })

  test('a failing state write never rejects a handler', async ($, on) => {
    let isBroken = false
    on('state.set', async (_$, e, next) => {
      if (isBroken) throw new Error('write failed')

      return next(e)
    })
    world(on)
    const clock = mock.clock(on)
    await start($)
    await chat($)
    await clock.settle()
    const ui = await $.ui.mount(PANE)
    isBroken = true
    await ui.press({ key: 'chat:#design' })
    await $.ui.input({ plugin: 'agents-chat', key: 'compose', text: 'hi' })
    expect((await chat($)).text).toContain('agent chat')
    await clock.settle()
    expect((await ui.findAll({ type: 'Button' })).length).toBeGreaterThan(0)
  })
})
