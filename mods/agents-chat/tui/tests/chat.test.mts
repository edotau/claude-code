// node:test, kept out of the mod's tests/ folder: `claude plugin test` runs *.test.ts there with no Node modules.
import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  allChat, expandHome, familyOf, fetchHistory, fetchRoster, historyArgv, mentionHint, mentions, parseCommand, parseHistory, parseRoster,
  receipt, relTime, sendArgv, sendMessage, sortChats, step, totalUnread, wrap,
} from '../../hooks/chat.ts'
import type { ChatSummary, Run } from '../../hooks/chat.ts'

const chat = (name: string, over: Partial<ChatSummary> = {}): ChatSummary =>
  ({ chat: name, kind: name.startsWith('@') ? 'dm' : 'room', unread: 0, total: 1, last_seq: 1, last_ts: 100, last_from: 'codex', last_text: 'x', ...over })

test('parseRoster keeps valid chats and peers and strips hostile text', () => {
  const r = parseRoster(JSON.stringify({
    self: 'claude-1',
    chats: [chat('#design', { unread: 2 }), { chat: 'no sigil' }, { chat: '@codex', last_text: 'a\u001b[31mb\u0000' }, 7],
    peers: [{ name: 'codex', kind: 'vendor', online: true, model: 'gpt' }, { name: '' }, { name: 'claude-2', pid: 4 }],
  }))
  assert.ok(r)
  assert.deepEqual(r.chats.map(c => [c.chat, c.kind, c.unread, c.last_text]), [['#design', 'room', 2, 'x'], ['@codex', 'dm', 0, 'ab']])
  assert.deepEqual(r.peers, [{ name: 'codex', kind: 'vendor', online: true, model: 'gpt' }, { name: 'claude-2', kind: 'claude', online: false, pid: 4 }])
  assert.equal(totalUnread(r), 2)
  assert.equal(parseRoster('not json'), null)
  assert.equal(parseRoster('[1]'), null)
})

test('parseHistory orders by seq and keeps files, readers and unread', () => {
  const h = parseHistory(JSON.stringify({ chat: '#all', self: 'me', members: ['me', 'codex'], messages: [
    { schema: 1, seq: 2, ts: 20, from: 'codex', text: 'two', unread: true },
    { schema: 1, seq: 1, ts: 10, from: 'me', text: 'one\nline', files: [{ path: '/tmp/a.md', copy: 'c' }, {}], read_by: ['codex'] },
    { seq: 3, text: 'no sender' },
  ] }))
  assert.ok(h)
  assert.deepEqual(h.messages.map(m => m.seq), [1, 2])
  assert.equal(h.messages[0]!.text, 'one line')
  assert.deepEqual(h.messages[0]!.files, [{ path: '/tmp/a.md', copy: 'c' }])
  assert.equal(h.messages[1]!.unread, true)
  assert.equal(receipt(h.messages[0]!, 'me', h.members), '✓✓')
  assert.equal(receipt({ ...h.messages[0]!, read_by: [] }, 'me', h.members), '✓')
  assert.equal(receipt(h.messages[1]!, 'me', h.members), '')
})

test('mentions and the mention hint', () => {
  assert.deepEqual(mentions('@codex see a@b.c and (@gemini), @codex.'), ['codex', 'gemini'])
  const peers = [{ name: 'copilot', kind: 'vendor', online: false }, { name: 'codex', kind: 'vendor', online: true }, { name: 'pi', kind: 'vendor', online: true }] as const
  assert.deepEqual(mentionHint('hey @co', peers), ['@codex', '@copilot'])
  assert.deepEqual(mentionHint('hey @co now', peers), [])
  assert.deepEqual(mentionHint('mail a@co', peers), [])
})

test('relative time reads seconds and milliseconds', () => {
  const now = 1_800_000_000_000
  assert.equal(relTime(now / 1000 - 2, now), 'now')
  assert.equal(relTime(now - 42_000, now), '42s')
  assert.equal(relTime(now / 1000 - 180, now), '3m')
  assert.equal(relTime(now - 7_200_000, now), '2h')
  assert.equal(relTime(now - 3 * 86_400_000, now), '3d')
  assert.equal(relTime(0, now), '')
})

test('rooms sort: everyone first, rooms before DMs, unread then newest then name', () => {
  const sorted = sortChats([chat('@codex', { unread: 9 }), chat('#b'), chat('#a'), chat('#old', { unread: 1, last_ts: 1 }), chat('#new', { last_ts: 500 }), chat('#all')])
  assert.deepEqual(sorted.map(c => c.chat), ['#all', '#old', '#new', '#a', '#b', '@codex'])
  assert.equal(allChat({ self: '', peers: [], chats: [chat('@all')] }), '@all')
  assert.equal(allChat(null), '#all')
})

test('composer commands', () => {
  assert.deepEqual(parseCommand('  hi there ', '#all'), { kind: 'send', chat: '#all', text: 'hi there' })
  assert.deepEqual(parseCommand('/dm @codex', '#all'), { kind: 'switch', chat: '@codex' })
  assert.deepEqual(parseCommand('/dm codex look at this', '#all'), { kind: 'send', chat: '@codex', text: 'look at this' })
  assert.deepEqual(parseCommand('/room #design', '#all'), { kind: 'switch', chat: '#design' })
  assert.deepEqual(parseCommand('/room design go', '@codex'), { kind: 'send', chat: '#design', text: 'go' })
  assert.deepEqual(parseCommand('/all ship it', '#design'), { kind: 'send', chat: '#all', text: 'ship it' })
  assert.deepEqual(parseCommand('/attach /tmp/my file.md', '#all'), { kind: 'attach', path: '/tmp/my file.md' })
  assert.equal(parseCommand('/attach', '#all').kind, 'error')
  assert.equal(parseCommand('/room bad name!', '#all').kind, 'send')
  assert.equal(parseCommand('/room !', '#all').kind, 'error')
  assert.equal(parseCommand('/dm', '#all').kind, 'error')
  assert.deepEqual(parseCommand('/tmp/x is a path, not a command', '#all'), { kind: 'send', chat: '#all', text: '/tmp/x is a path, not a command' })
  assert.deepEqual(parseCommand('   ', '#all'), { kind: 'none' })
})

test('step holds attachments until a message is sent', () => {
  const held = step(parseCommand('/attach ~/a.md', '#all'), '#all', [])
  assert.deepEqual(held.files, ['~/a.md'])
  assert.equal(held.send, undefined)
  const sent = step(parseCommand('see file', '#all'), '#all', held.files)
  assert.deepEqual(sent.send, { chat: '#all', text: 'see file', files: ['~/a.md'] })
  assert.deepEqual(sent.files, [])
  assert.deepEqual(step({ kind: 'none' }, '#all', ['x']).send, { chat: '#all', text: '', files: ['x'] })
  assert.equal(step({ kind: 'none' }, '#all', []).send, undefined)
  assert.equal(expandHome('~/a.md', '/home/u'), '/home/u/a.md')
  assert.equal(expandHome('/abs/~/a.md', '/home/u'), '/abs/~/a.md')
})

test('the bridge: argv, text on stdin, an old binary and a thrown runner never reject', async () => {
  assert.deepEqual(historyArgv('#all', { peek: true }), ['claude-code', 'agents', 'msg', '--history', '40', '--peek', '--format', 'json', '#all'])
  assert.deepEqual(sendArgv('@codex', { files: ['/a'], from: 'me', hasText: true }), ['claude-code', 'agents', 'msg', '--file', '/a', '--from', 'me', '@codex', '-'])
  const calls: { argv: readonly string[]; stdin?: string }[] = []
  const ok: Run = async (argv, stdin) => (calls.push({ argv, stdin }), { exitCode: 0, stdout: '', stderr: '' })
  assert.equal(await sendMessage(ok, '#all', '--not-a-flag'), '')
  assert.deepEqual([calls[0]!.argv.at(-1), calls[0]!.stdin], ['-', '--not-a-flag'])
  assert.match(await sendMessage(ok, 'nowhere', 'x'), /not a chat/)
  const old: Run = async () => ({ exitCode: 2, stdout: '', stderr: 'flag provided but not defined: -roster' })
  assert.deepEqual(await fetchRoster(old), { ok: false, unsupported: true, error: 'roster needs a newer claude-code' })
  const thrown: Run = async () => { throw new Error('spawn ENOENT') }
  const failed = await fetchHistory(thrown, '#all')
  assert.equal(failed.ok, false)
  assert.equal(!failed.ok && failed.unsupported, false)
  assert.match(await sendMessage(thrown, '#all', 'x'), /ENOENT/)
})

test('families and wrapping', () => {
  assert.deepEqual(['claude-79', 'codex', 'agy', 'gemini-2', 'copilot', 'opencode', 'pi', 'owner', 'pilot', 'bob'].map(familyOf),
    ['claude', 'codex', 'gemini', 'gemini', 'copilot', 'opencode', 'pi', 'owner', 'other', 'other'])
  assert.deepEqual(wrap('one two three', 7), ['one two', 'three'])
  assert.deepEqual(wrap('abcdefghij k', 4), ['abcd', 'efgh', 'ij k'])
  assert.deepEqual(wrap('', 10), [''])
})
