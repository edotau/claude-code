'use strict';
// Contract: the provider lists the harness's models, sends one request per turn in the model's wire format,
// reports streamed text and tool calls, retries a 401 once with a fresh token, and never logs a token.
const test = require('node:test');
const assert = require('node:assert/strict');
const { vscode } = require('./fake-vscode');
const { ChatProvider, EMPTY_CACHE_MS } = require('../lib/chat-provider');

const BASE = 'http://127.0.0.1:1/p/dev';
const HOST = 'https://dev.example.com';
const model = (id, wire, path, extra) => ({ provider: 'databricks', profile: 'dev', host: HOST, model_id: id, name: id, wire, state: 'ready', valid: true, path, contextWindow: 200000, maxOutputTokens: 32000, toolCalling: true, vision: false, ...extra });
const LISTING = { profiles: [{ profile: 'dev', host: HOST, base: BASE, models: [
  model('m-openai', 'openai', '/openai/chat/completions'),
  model('m-claude', 'anthropic', '/anthropic/v1/messages'),
  model('m-resp', 'responses', '/openai/responses', { statefulResponses: false }),
] }] };
const SECRET = 'cct_tokensecret1';

const sse = (...events) => ({ ok: true, status: 200, body: [new TextEncoder().encode(events.map((e) => `data: ${typeof e === 'string' ? e : JSON.stringify(e)}\n\n`).join(''))] });
const delta = (d, finish) => ({ choices: [{ delta: d, finish_reason: finish || null }] });

const THREE = { profiles: ['dev', 'qa', 'prod'].map((p) => ({ profile: p, host: `https://${p}.example.com`, base: `http://127.0.0.1:1/p/${p}`, models: [model(`m-${p}`, 'openai', '/openai/chat/completions', { profile: p, host: `https://${p}.example.com` })] })) };
const fakeState = (store = new Map()) => ({ store, get: (k) => store.get(k), update: async (k, v) => store.set(k, v) });

function setup(responses, { listing = LISTING, state } = {}) {
  const runs = [], fetches = [], logs = [];
  let n = 0;
  const run = async (argv) => {
    runs.push(argv.join(' '));
    if (argv[0] === 'configure') return JSON.stringify(listing);
    return `${SECRET}${n++}\n`;
  };
  const fetch = async (url, init) => {
    fetches.push({ url, init, body: JSON.parse(init.body) });
    return responses.shift();
  };
  return { runs, fetches, logs, provider: new ChatProvider({ run, fetch, state, log: (l) => logs.push(l) }) };
}

const text = (s) => new vscode.LanguageModelTextPart(s);
const user = (s) => ({ role: 1, content: [text(s)] });
const SYSTEM = { role: 3, content: [text('be brief')] };
const TOOL = { name: 'read', description: 'd', inputSchema: { type: 'object' } };
// A tool round trip: the assistant called read, the tool answered, the user follows up.
const HISTORY = [
  SYSTEM,
  user('hi'),
  { role: 2, content: [text('looking'), new vscode.LanguageModelToolCallPart('c0', 'read', { p: 0 })] },
  { role: 1, content: [new vscode.LanguageModelToolResultPart('c0', [text('file body')])] },
  user('thanks'),
];

async function chat(provider, modelName, messages, options) {
  const parts = [];
  await provider.provideLanguageModelChatResponse({ id: modelName.includes('/') ? modelName : `dev/${modelName}` }, messages, options || {}, { report: (p) => parts.push(p) }, { isCancellationRequested: false });
  return parts;
}
const textOfParts = (parts) => parts.filter((p) => p.value).map((p) => p.value).join('');
const callOf = (parts) => {
  const c = parts.find((p) => p.callId);
  return [c.callId, c.name, c.input];
};

test('models come from `configure vscode --models` and carry its limits', async () => {
  const { provider, runs } = setup([]);
  const infos = await provider.provideLanguageModelChatInformation();
  await provider.provideLanguageModelChatInformation();
  assert.deepEqual(runs, ['configure vscode --models'], 'listed once per session');
  assert.deepEqual(infos.map((i) => i.id), ['dev/m-openai', 'dev/m-claude', 'dev/m-resp']);
  assert.equal(infos[0].maxInputTokens, 200000 - 32000); // the window minus the reserved output
  assert.equal(infos[0].capabilities.toolCalling, true);
});

test('openai wire: chat/completions body, streamed text and a tool call', async () => {
  const { provider, fetches } = setup([sse(
    delta({ content: 'hel' }), delta({ content: 'lo' }),
    delta({ tool_calls: [{ index: 0, id: 'c1', function: { name: 'read', arguments: '{"p"' } }] }),
    delta({ tool_calls: [{ index: 0, function: { arguments: ':1}' } }] }, 'tool_calls'), '[DONE]')]);
  const parts = await chat(provider, 'm-openai', HISTORY, { tools: [TOOL] });
  const f = fetches[0];
  assert.equal(f.url, `${BASE}/openai/chat/completions`);
  assert.equal(f.init.headers.Authorization, `Bearer ${SECRET}0`);
  assert.deepEqual(f.body.messages, [
    { role: 'system', content: 'be brief' },
    { role: 'user', content: [{ type: 'text', text: 'hi' }] },
    { role: 'assistant', content: 'looking', tool_calls: [{ id: 'c0', type: 'function', function: { name: 'read', arguments: '{"p":0}' } }] },
    { role: 'tool', tool_call_id: 'c0', content: 'file body' },
    { role: 'user', content: [{ type: 'text', text: 'thanks' }] },
  ]);
  assert.equal(f.body.model, 'm-openai');
  assert.equal(f.body.stream, true);
  assert.equal(f.body.tools[0].function.name, 'read');
  assert.equal(textOfParts(parts), 'hello');
  assert.deepEqual(callOf(parts), ['c1', 'read', { p: 1 }]);
});

test('anthropic wire: Messages body with system on top, tool_use/tool_result blocks, SSE deltas', async () => {
  const { provider, fetches } = setup([sse(
    { type: 'message_start', message: {} },
    { type: 'content_block_start', index: 0, content_block: { type: 'text', text: '' } },
    { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'hel' } },
    { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'lo' } },
    { type: 'content_block_start', index: 1, content_block: { type: 'tool_use', id: 'tu1', name: 'read', input: {} } },
    { type: 'content_block_delta', index: 1, delta: { type: 'input_json_delta', partial_json: '{"p"' } },
    { type: 'content_block_delta', index: 1, delta: { type: 'input_json_delta', partial_json: ':1}' } },
    { type: 'message_delta', delta: { stop_reason: 'tool_use' } },
    { type: 'message_stop' })]);
  const parts = await chat(provider, 'm-claude', HISTORY, { tools: [TOOL] });
  const f = fetches[0];
  assert.equal(f.url, `${BASE}/anthropic/v1/messages`);
  assert.equal(f.init.headers.Authorization, `Bearer ${SECRET}0`);
  assert.equal(f.body.system, 'be brief');
  assert.equal(f.body.max_tokens, 32000);
  assert.deepEqual(f.body.messages, [
    { role: 'user', content: [{ type: 'text', text: 'hi' }] },
    { role: 'assistant', content: [{ type: 'text', text: 'looking' }, { type: 'tool_use', id: 'c0', name: 'read', input: { p: 0 } }] },
    { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'c0', content: 'file body' }] },
    { role: 'user', content: [{ type: 'text', text: 'thanks' }] },
  ]);
  assert.deepEqual(f.body.tools, [{ name: 'read', description: 'd', input_schema: { type: 'object' } }]);
  assert.equal(textOfParts(parts), 'hello');
  assert.deepEqual(callOf(parts), ['tu1', 'read', { p: 1 }]);
});

test('responses wire: full-history input items, function_call events, nothing stored', async () => {
  const { provider, fetches } = setup([sse(
    { type: 'response.output_text.delta', output_index: 0, delta: 'hel' },
    { type: 'response.output_text.delta', output_index: 0, delta: 'lo' },
    { type: 'response.output_item.added', output_index: 1, item: { type: 'function_call', id: 'fc_1', call_id: 'c1', name: 'read', arguments: '' } },
    { type: 'response.function_call_arguments.delta', output_index: 1, item_id: 'fc_1', delta: '{"p"' },
    { type: 'response.function_call_arguments.delta', output_index: 1, item_id: 'fc_1', delta: ':1}' },
    { type: 'response.function_call_arguments.done', output_index: 1, item_id: 'fc_1', arguments: '{"p":1}' },
    { type: 'response.output_item.done', output_index: 1, item: { type: 'function_call', id: 'fc_1', call_id: 'c1', name: 'read', arguments: '{"p":1}' } },
    { type: 'response.completed', response: {} })]);
  const parts = await chat(provider, 'm-resp', HISTORY, { tools: [TOOL] });
  const f = fetches[0];
  assert.equal(f.url, `${BASE}/openai/responses`);
  assert.equal(f.body.store, false);
  assert.equal(f.body.instructions, 'be brief');
  assert.deepEqual(f.body.input, [
    { role: 'user', content: [{ type: 'input_text', text: 'hi' }] },
    { role: 'assistant', content: [{ type: 'output_text', text: 'looking' }] },
    { type: 'function_call', call_id: 'c0', name: 'read', arguments: '{"p":0}' },
    { type: 'function_call_output', call_id: 'c0', output: 'file body' },
    { role: 'user', content: [{ type: 'input_text', text: 'thanks' }] },
  ]);
  assert.deepEqual(f.body.tools, [{ type: 'function', name: 'read', description: 'd', parameters: { type: 'object' } }]);
  assert.equal(textOfParts(parts), 'hello');
  assert.deepEqual(callOf(parts), ['c1', 'read', { p: 1 }]);
});

test('a stream that ends before the model finished is an error', async () => {
  const { provider } = setup([sse(delta({ content: 'partial' }))]);
  await assert.rejects(chat(provider, 'm-openai', [user('x')]), /ended before the model finished/);
});

test('a 401 fetches one new token and retries once; no token reaches the log', async () => {
  const { provider, fetches, runs, logs } = setup([{ status: 401, ok: false }, sse(delta({ content: 'ok' }, 'stop'), '[DONE]')]);
  const parts = await chat(provider, 'm-openai', [user('x')]);
  assert.equal(parts[0].value, 'ok');
  assert.equal(fetches.length, 2);
  assert.equal(runs.filter((r) => r.includes('--client-token')).length, 2, 'initial mint + one renewal');
  assert.equal(fetches[0].init.headers.Authorization, `Bearer ${SECRET}0`);
  assert.equal(fetches[1].init.headers.Authorization, `Bearer ${SECRET}1`);
  assert.ok(logs.length > 0 && !logs.join('\n').includes('cct_'), 'log holds byte counts only');
});

const ask = (provider) => chat(provider, 'm-openai', [user('x')]);

test('two concurrent 401s share one refresh', async () => {
  const { provider, runs } = setup([{ status: 401, ok: false }, { status: 401, ok: false }, sse(delta({ content: 'a' }, 'stop')), sse(delta({ content: 'b' }, 'stop'))]);
  await provider.provideLanguageModelChatInformation();
  await provider.tokens.get('dev');
  await Promise.all([ask(provider), ask(provider)]);
  assert.equal(runs.filter((r) => r.includes('--client-token')).length, 2, 'initial mint + one shared refresh for both callers');
});

test('a second 401 after the refresh surfaces the proxy error and logs no token', async () => {
  const body = async () => 'invalid session token';
  const { provider, runs, logs } = setup([{ status: 401, ok: false }, { status: 401, ok: false, text: body }]);
  await assert.rejects(ask(provider), /proxy returned 401: invalid session token/);
  assert.equal(runs.filter((r) => r.includes('--client-token')).length, 2, 'initial mint + one refresh, no loop');
  assert.ok(logs.length > 0 && !logs.join('\n').includes('cct_'), 'log holds byte counts only');
});

const infosOf = (provider) => provider.provideLanguageModelChatInformation();
const SAME = { profiles: ['dev', 'qa'].map((p) => ({ profile: p, base: `http://127.0.0.1:1/p/${p}`, models: [model('shared', 'openai', '/openai/chat/completions')] })) };

test('every profile is enabled by default and listed at once, with unique profile-carrying ids', async () => {
  const { provider } = setup([], { listing: THREE, state: fakeState() });
  const infos = await infosOf(provider);
  assert.deepEqual(infos.map((i) => i.id), ['dev/m-dev', 'qa/m-qa', 'prod/m-prod']);
  assert.ok(infos.every((i) => i.name === `◆ ${i.id.split('/')[1]}` && i.detail.includes(i.id.split('/')[0])));
});

test('the same model id in two profiles stays distinct and each request goes to its own base', async () => {
  const { provider, fetches, runs } = setup([sse(delta({ content: 'a' }, 'stop')), sse(delta({ content: 'b' }, 'stop'))], { listing: SAME, state: fakeState() });
  assert.deepEqual((await infosOf(provider)).map((i) => i.id), ['dev/shared', 'qa/shared']);
  await chat(provider, 'dev/shared', [user('x')]);
  await chat(provider, 'qa/shared', [user('x')]);
  assert.deepEqual(fetches.map((f) => f.url), ['http://127.0.0.1:1/p/dev/openai/chat/completions', 'http://127.0.0.1:1/p/qa/openai/chat/completions']);
  assert.deepEqual(fetches.map((f) => f.body.model), ['shared', 'shared'], 'the wire carries the plain model id');
  assert.deepEqual(runs.filter((r) => r.includes('--client-token')).map((r) => r.split(' ')[5]), ['dev', 'qa'], 'a token per profile');
});

test('only enabled profiles are listed; the choice persists, survives a restart and ignores vanished profiles', async () => {
  const state = fakeState();
  const first = setup([], { listing: THREE, state }).provider;
  let fired = 0;
  first.onDidChangeLanguageModelChatInformation(() => fired++);
  await first.setEnabled('qa', false);
  await first.setEnabled('nope', true);
  assert.equal(fired, 1, 'an unknown profile changes nothing');
  assert.deepEqual(state.store.get('databricksModels.enabledProfiles'), ['dev', 'prod']);
  assert.deepEqual((await infosOf(first)).map((i) => i.id), ['dev/m-dev', 'prod/m-prod']);
  state.store.set('databricksModels.enabledProfiles', ['prod', 'gone']);
  assert.deepEqual((await infosOf(setup([], { listing: THREE, state }).provider)).map((i) => i.id), ['prod/m-prod']);
  await first.setEnabled('qa', true);
  assert.deepEqual(state.store.get('databricksModels.enabledProfiles'), ['qa', 'prod'], 'listing order, from the stored choice');
  await first.setEnabled(null, false);
  assert.deepEqual(state.store.get('databricksModels.enabledProfiles'), [], 'the All switch turns every profile off');
  await first.setEnabled(null, true);
  assert.equal(state.store.get('databricksModels.enabledProfiles').length, 3, 'and every profile back on');
});

test('Refresh refetches the list and keeps the enabled profiles', async () => {
  const { provider, runs } = setup([], { listing: THREE, state: fakeState(new Map([['databricksModels.enabledProfiles', ['prod']]])) });
  await infosOf(provider);
  provider.refresh();
  assert.deepEqual((await infosOf(provider)).map((i) => i.id), ['prod/m-prod']);
  assert.equal(runs.filter((r) => r.startsWith('configure')).length, 2);
});

test('AI Gateway models are dropped by name suffix or flag', async () => {
  const listing = { profiles: [{ profile: 'dev', base: BASE, models: [
    model('keep', 'openai', '/x'),
    model('g1', 'openai', '/x', { name: 'Some Model (AI Gateway)' }),
    model('g2', 'openai', '/x', { gateway: true }),
    model('g3', 'openai', '/x', { aiGateway: true }),
  ] }] };
  const { provider } = setup([], { listing, state: fakeState() });
  assert.deepEqual((await infosOf(provider)).map((i) => i.id), ['dev/keep']);
});

test('a model of a disabled profile is still served on its own route, even before any listing', async () => {
  const { provider, fetches } = setup([sse(delta({ content: 'ok' }, 'stop'))], { listing: THREE, state: fakeState(new Map([['databricksModels.enabledProfiles', ['dev']]])) });
  await provider.provideLanguageModelChatResponse({ id: 'prod/m-prod' }, [user('x')], {}, { report() {} }, { isCancellationRequested: false });
  assert.equal(fetches[0].url, 'http://127.0.0.1:1/p/prod/openai/chat/completions');
});

test('models tab data groups every profile, sorted, with no base URL or path', async () => {
  const { panelData } = require('../lib/models-panel');
  const listing = { profiles: ['dev', 'qa'], hosts: { dev: HOST, qa: 'https://qa.example.com' }, models: new Map([
    ['qa:z', { model_id: 'z', profile: 'qa', wire: 'openai', base: BASE, path: '/x' }],
    ['dev:b', { model_id: 'b', profile: 'dev', wire: 'anthropic', vision: true }],
    ['dev:a', { model_id: 'a', profile: 'dev', wire: 'openai', toolCalling: false }],
  ]) };
  const d = panelData(listing, ['qa']);
  assert.deepEqual(d.enabled, ['qa']);
  assert.deepEqual(d.byProfile.dev.map((m) => m.id), ['a', 'b']);
  assert.equal(d.byProfile.dev[0].toolCalling, false);
  assert.equal(d.byProfile.dev[1].vision, true);
  assert.ok(!JSON.stringify(d).includes(BASE));
});

test('forProfile lists only its own profile with provider/auth glyph and detail', async () => {
  const listing = {
    profiles: [
      { profile: 'dev', host: 'https://dev.example.com', base: 'http://127.0.0.1:1/p/dev', models: [model('databricks-claude-opus-4-5', 'anthropic', '/v1/messages', { name: 'claude-opus-4-5' })] },
      { profile: 'prod', host: 'https://prod.example.com', base: 'http://127.0.0.1:1/p/prod', models: [model('databricks-claude-haiku-4-5', 'anthropic', '/v1/messages', { name: 'claude-haiku-4-5' })] },
      { profile: 'gw-dev', host: 'https://dev.example.com', base: 'http://127.0.0.1:1/p/gw-dev', models: [model('system.ai.gemini-4-carbon', 'anthropic', '/v1/messages', { profile: 'gw-dev', name: 'system.ai.gemini-4-carbon' })] },
      { profile: 'gemini-api', account: { provider: 'google', auth: { kind: 'key' } }, host: 'https://generativelanguage.googleapis.com/v1beta', base: 'http://127.0.0.1:1/p/gemini-api', models: [model('gemini-4-carbon', 'anthropic', '/v1/messages', { provider: 'google', profile: 'gemini-api', name: 'gemini-4-carbon (google)' })] },
    ],
  };
  const { provider } = setup([], { listing, state: fakeState() });
  const devInfos = await provider.forProfile('dev').provideLanguageModelChatInformation();
  const prodInfos = await provider.forProfile('prod').provideLanguageModelChatInformation();
  const gwInfos = await provider.forProfile('gw-dev').provideLanguageModelChatInformation();
  const googleInfos = await provider.forProfile('gemini-api').provideLanguageModelChatInformation();
  assert.deepEqual(devInfos.map((i) => [i.id, i.name, i.detail]), [['dev/databricks-claude-opus-4-5', '◆ claude-opus-4-5', '◆ [dev] - DBX']]);
  assert.deepEqual(prodInfos.map((i) => [i.id, i.name, i.detail]), [['prod/databricks-claude-haiku-4-5', '◆ claude-haiku-4-5', '◆ [prod] - DBX']]);
  assert.deepEqual(gwInfos.map((i) => [i.id, i.name, i.detail]), [['gw-dev/system.ai.gemini-4-carbon', '◆ system.ai.gemini-4-carbon', '◆ [gw-dev] - AI Gateway']]);
  assert.deepEqual(googleInfos.map((i) => [i.id, i.name, i.detail]), [['gemini-api/gemini-4-carbon', '✦⚿ gemini-4-carbon (google)', '✦⚿ [gemini-api] - Google']]);
  assert.deepEqual(await provider.forProfile('missing').provideLanguageModelChatInformation(), []);
});

test('empty listing logs warnings and profile errors, shares cache within EMPTY_CACHE_MS, and refetches after', async () => {
  let now = 1000;
  let calls = 0;
  const logs = [];
  const run = async () => {
    calls++;
    if (calls === 1) {
      return JSON.stringify({
        warnings: ['not verified: run claude-code gateway models --discover'],
        profiles: [{ profile: 'dev', host: HOST, base: BASE, models: [], error: '0 verified models in reach.db' }],
      });
    }
    return JSON.stringify(LISTING);
  };
  const provider = new ChatProvider({ run, log: (l) => logs.push(l), state: fakeState(), now: () => now });
  assert.deepEqual(await infosOf(provider), []);
  assert.deepEqual(await infosOf(provider), []);
  assert.equal(calls, 1, 'empty listing shared during EMPTY_CACHE_MS');
  assert.ok(logs.some((l) => l.includes('warning: not verified')));
  assert.ok(logs.some((l) => l.includes('profile dev: 0 verified models')));
  now += EMPTY_CACHE_MS;
  assert.equal((await infosOf(provider)).length, 3, 'refetches after EMPTY_CACHE_MS');
  now += EMPTY_CACHE_MS * 10;
  assert.equal((await infosOf(provider)).length, 3);
  assert.equal(calls, 2, 'non-empty listing stays cached for the session');
});
