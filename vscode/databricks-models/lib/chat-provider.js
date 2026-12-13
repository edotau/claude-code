'use strict';
// Databricks models in VS Code's chat picker via the loopback proxy; the list is `configure vscode --models`.
const vscode = require('vscode');

const VENDOR = 'claude-code-databricks';
const SYSTEM_ROLE = 3; // Copilot Chat's system prompt; the stable API names only User and Assistant
const UNAUTHORIZED = 401;
const DEFAULT_INPUT = 128000; // when the harness lists no window
const DEFAULT_OUTPUT = 32000;
const ERROR_BODY_MAX = 300;
const EMPTY_CACHE_MS = 5000; // empty listings retry after 5s instead of sticking for the whole session
const ANTHROPIC_VERSION = '2023-06-01';
const AGENT_HEADER = { 'X-Claude-Code-Agent': 'vscode' };

const isSystem = (m) => Number(m.role) === SYSTEM_ROLE;
const isAssistant = (m) => m.role === vscode.LanguageModelChatMessageRole.Assistant;
const parts = (content, ctor) => content.filter((p) => p instanceof ctor);
const textOf = (p) => (p instanceof vscode.LanguageModelTextPart ? p.value : '');
const joinText = (content) => content.map(textOf).join('');
// Character count of message parts; tool results count through their own content, so large outputs are budgeted.
const partsLength = (content) =>
  content.reduce((n, p) => {
    if (p instanceof vscode.LanguageModelToolResultPart) return n + partsLength(p.content || []);
    if (p instanceof vscode.LanguageModelTextPart) return n + p.value.length;
    return n + JSON.stringify(p.input || '').length;
  }, 0);
const isImage = (p) => p instanceof vscode.LanguageModelDataPart && p.mimeType.startsWith('image/');
const base64Of = (p) => Buffer.from(p.data).toString('base64');
const imagesOf = (message) => {
  const results = parts(message.content, vscode.LanguageModelToolResultPart);
  return [...results.flatMap((r) => r.content), ...message.content].filter(isImage);
};
const toolsOf = (options) => (options && options.tools) || [];
const isRequired = (options) => Boolean(options && options.toolMode === vscode.LanguageModelChatToolMode.Required && toolsOf(options).length);
/** The request's `tools` (wire-shaped by `shape`) and, in Required mode, its `tool_choice`; nothing without tools. */
const toolFields = (options, shape, required) =>
  toolsOf(options).length ? { tools: toolsOf(options).map(shape), ...(isRequired(options) ? { tool_choice: required } : {}) } : {};
const schemaOf = (t) => t.inputSchema || { type: 'object', properties: {} };

// ---- openai: chat/completions ----

/** One VS Code chat message becomes the OpenAI messages it stands for (tool results are their own messages). */
function openaiMessages(message) {
  const text = joinText(message.content);
  if (isSystem(message)) return [{ role: 'system', content: text }];
  if (isAssistant(message)) {
    const tool_calls = parts(message.content, vscode.LanguageModelToolCallPart).map((c) => ({
      id: c.callId, type: 'function', function: { name: c.name, arguments: JSON.stringify(c.input) },
    }));
    return text || tool_calls.length ? [{ role: 'assistant', content: text || null, ...(tool_calls.length ? { tool_calls } : {}) }] : [];
  }
  const results = parts(message.content, vscode.LanguageModelToolResultPart);
  const content = [
    ...(text ? [{ type: 'text', text }] : []),
    ...imagesOf(message).map((p) => ({ type: 'image_url', image_url: { url: `data:${p.mimeType};base64,${base64Of(p)}` } })),
  ];
  return [
    ...results.map((r) => ({ role: 'tool', tool_call_id: r.callId, content: joinText(r.content) })),
    ...(content.length ? [{ role: 'user', content }] : []),
  ];
}

function openaiRequest(m, messages, options) {
  return {
    model: m.id,
    messages: messages.flatMap(openaiMessages),
    stream: true,
    ...toolFields(options, (t) => ({ type: 'function', function: { name: t.name, description: t.description, parameters: schemaOf(t) } }), 'required'),
  };
}

// ---- anthropic: Messages ----

function anthropicMessage(message) {
  const text = joinText(message.content);
  if (isAssistant(message)) {
    const uses = parts(message.content, vscode.LanguageModelToolCallPart).map((c) => ({ type: 'tool_use', id: c.callId, name: c.name, input: c.input || {} }));
    const content = [...(text ? [{ type: 'text', text }] : []), ...uses];
    return content.length ? [{ role: 'assistant', content }] : [];
  }
  const results = parts(message.content, vscode.LanguageModelToolResultPart).map((r) => ({
    type: 'tool_result', tool_use_id: r.callId, content: joinText(r.content),
  }));
  const images = imagesOf(message).map((p) => ({ type: 'image', source: { type: 'base64', media_type: p.mimeType, data: base64Of(p) } }));
  const content = [...results, ...(text ? [{ type: 'text', text }] : []), ...images];
  return content.length ? [{ role: 'user', content }] : [];
}

function anthropicRequest(m, messages, options) {
  const system = messages.filter(isSystem).map((s) => joinText(s.content)).join('\n\n');
  return {
    model: m.id,
    max_tokens: m.maxOutputTokens || DEFAULT_OUTPUT,
    stream: true,
    ...(system ? { system } : {}),
    messages: messages.filter((x) => !isSystem(x)).flatMap(anthropicMessage),
    ...toolFields(options, (t) => ({ name: t.name, description: t.description, input_schema: schemaOf(t) }), { type: 'any' }),
  };
}

// ---- responses: OpenAI Responses API, full history each turn (nothing is stored server-side) ----

function responsesItems(message) {
  const text = joinText(message.content);
  if (isAssistant(message)) {
    const calls = parts(message.content, vscode.LanguageModelToolCallPart).map((c) => ({
      type: 'function_call', call_id: c.callId, name: c.name, arguments: JSON.stringify(c.input || {}),
    }));
    return [...(text ? [{ role: 'assistant', content: [{ type: 'output_text', text }] }] : []), ...calls];
  }
  const results = parts(message.content, vscode.LanguageModelToolResultPart).map((r) => ({
    type: 'function_call_output', call_id: r.callId, output: joinText(r.content),
  }));
  const content = [
    ...(text ? [{ type: 'input_text', text }] : []),
    ...imagesOf(message).map((p) => ({ type: 'input_image', image_url: `data:${p.mimeType};base64,${base64Of(p)}` })),
  ];
  return [...results, ...(content.length ? [{ role: 'user', content }] : [])];
}

function responsesRequest(m, messages, options) {
  const instructions = messages.filter(isSystem).map((s) => joinText(s.content)).join('\n\n');
  return {
    model: m.id,
    store: false,
    stream: true,
    max_output_tokens: m.maxOutputTokens || DEFAULT_OUTPUT,
    ...(instructions ? { instructions } : {}),
    input: messages.filter((x) => !isSystem(x)).flatMap(responsesItems),
    ...toolFields(options, (t) => ({ type: 'function', name: t.name, description: t.description, parameters: schemaOf(t) }), 'required'),
  };
}

// ---- streams ----

/** Yields each SSE `data:` payload of a fetch response body as parsed JSON, stopping at [DONE]. */
async function* sseEvents(body) {
  const decoder = new TextDecoder();
  let buffer = '';
  const dataOf = (line) => (line.startsWith('data:') ? line.slice(5).trim() : '');
  for await (const chunk of body) {
    buffer += decoder.decode(chunk, { stream: true });
    const lines = buffer.split('\n');
    buffer = lines.pop();
    for (const line of lines) {
      const data = dataOf(line);
      if (data === '[DONE]') return;
      if (data) yield JSON.parse(data);
    }
  }
  const last = dataOf(buffer + decoder.decode());
  if (last && last !== '[DONE]') yield JSON.parse(last);
}

const errorText = (e) => (typeof e === 'string' ? e : (e && e.message) || JSON.stringify(e));
const deltaText = (c) => (typeof c === 'string' ? c : (c || []).filter((b) => b.type === 'text').map((b) => b.text || '').join(''));

/** The completed tool calls as VS Code parts; the arguments must parse to a JSON object. */
function* toolCallParts(calls) {
  for (const c of calls.filter(Boolean)) {
    let input;
    try {
      input = c.args.trim() ? JSON.parse(c.args) : {};
    } catch {
      input = undefined;
    }
    if (typeof input !== 'object' || input === null || Array.isArray(input)) throw new Error(`The model called ${c.name} with arguments that are not a JSON object.`);
    yield new vscode.LanguageModelToolCallPart(c.id, c.name, input);
  }
}

const unfinished = () => new Error('The response ended before the model finished. Try again.');
const stoppedEarly = (why) => new Error(`The model stopped before finishing the response (${why}).`);

const OPENAI_FINISHED = new Set(['stop', 'tool_calls', 'function_call']);

function addFragment(calls, f) {
  const call = (calls[f.index || 0] ||= { id: '', name: '', args: '' });
  call.id = f.id || call.id;
  call.name = (f.function && f.function.name) || call.name;
  call.args += (f.function && f.function.arguments) || '';
}

/** chat/completions chunks to VS Code parts: text as it streams, tool calls once complete. */
async function* openaiReplies(events) {
  const calls = [];
  let finish;
  for await (const event of events) {
    if (event.error) throw new Error(errorText(event.error));
    for (const choice of event.choices || []) {
      const delta = choice.delta || {};
      const text = deltaText(delta.content);
      if (text) yield new vscode.LanguageModelTextPart(text);
      for (const f of delta.tool_calls || []) addFragment(calls, f);
      finish = choice.finish_reason || finish;
      if (finish && !OPENAI_FINISHED.has(finish)) throw stoppedEarly(finish);
    }
  }
  if (!finish) throw unfinished();
  yield* toolCallParts(calls);
}

const ANTHROPIC_FINISHED = new Set(['end_turn', 'tool_use', 'stop_sequence']);

/** Messages SSE: text_delta text, tool_use blocks with input_json_delta fragments, stop_reason on message_delta. */
async function* anthropicReplies(events) {
  const calls = [];
  let finish;
  for await (const event of events) {
    if (event.type === 'error') throw new Error(errorText(event.error));
    if (event.type === 'content_block_start' && event.content_block && event.content_block.type === 'tool_use') {
      calls[event.index] = { id: event.content_block.id, name: event.content_block.name, args: '' };
    } else if (event.type === 'content_block_delta' && event.delta) {
      if (event.delta.type === 'text_delta' && event.delta.text) yield new vscode.LanguageModelTextPart(event.delta.text);
      if (event.delta.type === 'input_json_delta' && calls[event.index]) calls[event.index].args += event.delta.partial_json || '';
    } else if (event.type === 'message_delta' && event.delta && event.delta.stop_reason) {
      finish = event.delta.stop_reason;
      if (!ANTHROPIC_FINISHED.has(finish)) throw stoppedEarly(finish);
    }
  }
  if (!finish) throw unfinished();
  yield* toolCallParts(calls);
}

/** Responses SSE: output_text.delta text; function_call items filled by their argument events (by output_index). */
async function* responsesReplies(events) {
  const calls = [];
  let done = false;
  for await (const event of events) {
    const i = event.output_index;
    if (event.type === 'error') throw new Error(errorText(event));
    if (event.type === 'response.failed') throw new Error(errorText((event.response && event.response.error) || 'the response failed'));
    if (event.type === 'response.incomplete') throw stoppedEarly((event.response && event.response.incomplete_details && event.response.incomplete_details.reason) || 'incomplete');
    if (event.type === 'response.output_text.delta' && event.delta) yield new vscode.LanguageModelTextPart(event.delta);
    if (event.type === 'response.output_item.added' && event.item && event.item.type === 'function_call') {
      calls[i] = { id: event.item.call_id || event.item.id, name: event.item.name, args: event.item.arguments || '' };
    } else if (event.type === 'response.function_call_arguments.delta' && calls[i]) {
      calls[i].args += event.delta || '';
    } else if (event.type === 'response.output_item.done' && event.item && event.item.type === 'function_call' && calls[i]) {
      calls[i].args = event.item.arguments || calls[i].args;
    } else if (event.type === 'response.completed') {
      done = true;
    }
  }
  if (!done) throw unfinished();
  yield* toolCallParts(calls);
}

const WIRES = {
  openai: { request: openaiRequest, replies: openaiReplies, headers: {} },
  anthropic: { request: anthropicRequest, replies: anthropicReplies, headers: { 'anthropic-version': ANTHROPIC_VERSION } },
  responses: { request: responsesRequest, replies: responsesReplies, headers: {} },
};

// ---- tokens ----

/** Per-profile proxy session tokens (opaque, no expiry): kept until the proxy rejects one. */
class ProxyTokens {
  constructor(run, log) {
    this.run = run; // (argv) => Promise<stdout>
    this.log = log;
    this.cache = new Map();
    this.renewing = new Map(); // profile -> in-flight refresh, shared by every caller holding the rejected token
  }

  async get(profile) {
    if (!this.cache.has(profile)) this.cache.set(profile, await this.mint(profile));
    return this.cache.get(profile);
  }

  /** A token the proxy rejected: one fresh client-token mint serves every caller still holding it. */
  async renew(profile, rejected) {
    const current = this.cache.get(profile);
    if (current !== undefined && current !== rejected) return current;
    if (!this.renewing.has(profile)) {
      const flight = this.mint(profile)
        .then((token) => this.cache.set(profile, token).get(profile))
        .finally(() => this.renewing.delete(profile));
      this.renewing.set(profile, flight);
    }
    return this.renewing.get(profile);
  }

  async mint(profile) {
    const argv = ['gateway', 'proxy', '--client-token', 'vscode', '--profile', profile, '--secret'];
    let out;
    try {
      out = await this.run(argv);
    } catch (err) {
      this.log(`token for ${profile} failed (${err.message}); starting the proxy and retrying once`);
      await this.run(['gateway', 'proxy', '--restart']);
      out = await this.run(argv);
    }
    const token = String(out).trim();
    if (!token) throw new Error(`claude-code gateway proxy --client-token printed nothing for ${profile}`);
    this.log(`token for ${profile}: ${token.length} bytes, kept until the proxy rejects it`);
    return token;
  }
}

// ---- provider ----

const ENABLED_KEY = 'databricksModels.enabledProfiles'; // globalState: the profile names whose models the picker lists
const GATEWAY_SUFFIX = /\(AI Gateway\)\s*$/i;

/** AI Gateway entries are not served through the profile proxy; the harness listing should not emit them. */
const isGateway = (m) => GATEWAY_SUFFIX.test(String(m.name || '')) || m.gateway === true || m.aiGateway === true;
/** The picker/route id of a model: unique across profiles even when two profiles serve the same model id. */
const modelKey = (profile, id) => `${profile}/${id}`;

function providerBadge(profile, provider, authKind) {
  const p = String(profile || '');
  if (p === 'ultra-rotate') return { glyph: '⟳', suffix: 'Auto Rotate', kind: 'ultra', apiKey: false };
  const prov = String(provider || '').toLowerCase();
  const isKey = authKind === 'key' || authKind === 'pat' || p === 'gemini-api' || p.endsWith('-api');
  if (prov === 'google' || p === 'gemini-api') return { glyph: isKey ? '✦⚿' : '✦', suffix: 'Google', kind: 'google', apiKey: isKey };
  if (prov === 'ai-gateway' || p.startsWith('gw-')) return { glyph: '◆', suffix: 'AI Gateway', kind: 'databricks', apiKey: false };
  if (prov === 'magnitude' || p === 'magnitude') return { glyph: '◈', suffix: 'Local', kind: 'local', apiKey: false };
  return { glyph: '◆', suffix: 'DBX', kind: 'databricks', apiKey: false };
}

class ChatProvider {
  /** deps: run(argv) -> stdout of the claude-code binary, fetch, log(line), state (globalState-like get/update). */
  constructor({ run, fetch: fetchFn = globalThis.fetch, log = () => {}, state, now = Date.now }) {
    this.run = run;
    this.fetch = fetchFn;
    this.log = log;
    this.state = state;
    this.now = now;
    this.tokens = new ProxyTokens(run, log);
    this.listing = undefined; // session cache of the harness list: Promise<{profiles, models: Map<profile/id, {...}>}>
    this.emptyUntil = 0;
    this.changed = new vscode.EventEmitter();
    this.onDidChangeLanguageModelChatInformation = this.changed.event;
  }

  /** Drops the cached model list and asks VS Code to list again. */
  refresh() {
    this.listing = undefined;
    this.emptyUntil = 0;
    this.changed.fire();
  }

  async load() {
    const parsed = JSON.parse(await this.run(['configure', 'vscode', '--models']));
    const raw = parsed.profiles || [];
    for (const w of parsed.warnings || []) if (w) this.log(`warning: ${w}`);
    const models = new Map();
    const hosts = {};
    const providers = {};
    for (const p of raw) {
      const prov = (p.account && p.account.provider) || '';
      const authKind = (p.account && p.account.auth && p.account.auth.kind) || '';
      hosts[p.profile] = p.host || '';
      providers[p.profile] = { provider: prov, authKind };
      if (p.error) this.log(`profile ${p.profile}: ${p.error}`);
      for (const m of p.models || []) {
        const id = m.model_id;
        if (id && !isGateway(m)) models.set(modelKey(p.profile, id), { ...m, id, profile: p.profile, provider: prov || m.provider || '', authKind, host: p.host || m.host || '', base: p.base });
      }
    }
    this.log(`models: ${models.size} across ${raw.length} profile(s)`);
    return { profiles: raw.map((p) => p.profile), hosts, providers, models };
  }

  /** The cached list, loading it once; failed loads are not cached and empty loads expire after EMPTY_CACHE_MS. */
  async ensure() {
    if (this.listing && this.emptyUntil > 0 && this.now() >= this.emptyUntil) {
      this.listing = undefined;
      this.emptyUntil = 0;
    }
    const pending = (this.listing ||= this.load());
    try {
      const res = await pending;
      if (this.listing === pending) this.emptyUntil = res.models.size === 0 ? this.now() + EMPTY_CACHE_MS : 0;
      return res;
    } catch (err) {
      if (this.listing === pending) {
        this.listing = undefined;
        this.emptyUntil = 0;
      }
      throw err;
    }
  }

  /**
   * The enabled profiles in listing order: the stored choice minus vanished profiles,
   * every profile when none is stored.
   */
  enabledOf(profiles) {
    const stored = this.state && this.state.get(ENABLED_KEY);
    if (!Array.isArray(stored)) return [...profiles];
    return profiles.filter((p) => stored.includes(p));
  }

  /** The enabled profiles and every profile the harness returned. */
  async summary() {
    const { profiles } = await this.ensure();
    return { enabled: this.enabledOf(profiles), profiles };
  }

  /** Turns one profile (null: all) on or off; unknown ones are ignored. Persists and asks VS Code to list again. */
  async setEnabled(profile, on) {
    const { profiles } = await this.ensure();
    const names = profile === null ? profiles : [profile];
    if (!names.every((p) => profiles.includes(p))) return;
    const next = new Set(this.enabledOf(profiles));
    for (const p of names) {
      if (on) next.add(p);
      else next.delete(p);
    }
    if (this.state) await this.state.update(ENABLED_KEY, profiles.filter((p) => next.has(p)));
    this.changed.fire();
  }

  async provideLanguageModelChatInformation(profileFilter) {
    let listing;
    try {
      listing = await this.ensure();
    } catch (err) {
      this.log(`model list failed: ${err.message}`);
      return [];
    }
    const enabled = new Set(this.enabledOf(listing.profiles));
    return [...listing.models]
      .filter(([, m]) => enabled.has(m.profile) && (!profileFilter || m.profile === profileFilter))
      .map(([id, m]) => {
        const b = providerBadge(m.profile, m.provider, m.authKind);
        const label = m.name && m.name !== m.id ? m.name : m.id;
        return {
          id,
          name: `${b.glyph} ${label}`,
          family: id,
          version: '1.0.0',
          detail: `${b.glyph} [${m.profile}] - ${b.suffix}`,
          // the window holds input and the reserved output, so the picker's input limit leaves room for the reply
          maxInputTokens: Math.max(1, (m.contextWindow || DEFAULT_INPUT) - (m.maxOutputTokens || DEFAULT_OUTPUT)),
          maxOutputTokens: m.maxOutputTokens || DEFAULT_OUTPUT,
          capabilities: { toolCalling: m.toolCalling !== false, imageInput: m.vision === true },
        };
      });
  }

  /** This provider limited to one profile's models: VS Code shows each registered vendor as its own tab. */
  forProfile(profile) {
    return {
      onDidChangeLanguageModelChatInformation: this.onDidChangeLanguageModelChatInformation,
      provideLanguageModelChatInformation: () => this.provideLanguageModelChatInformation(profile),
      provideTokenCount: (...a) => this.provideTokenCount(...a),
      provideLanguageModelChatResponse: (...a) => this.provideLanguageModelChatResponse(...a),
    };
  }

  async provideTokenCount(_model, input) {
    if (typeof input === 'string') return Math.ceil(input.length / 4);
    return Math.ceil(partsLength(input.content) / 4);
  }

  async post(m, wire, body, token, signal) {
    return this.fetch(`${m.base}${m.path}`, {
      method: 'POST',
      headers: { ...AGENT_HEADER, ...wire.headers, Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
      signal,
    });
  }

  /** The streaming response; a 401 renews the token once and retries once. */
  async open(m, wire, body, signal) {
    let bearer = await this.tokens.get(m.profile);
    let res = await this.post(m, wire, body, bearer, signal);
    if (res.status === UNAUTHORIZED) {
      await res.body?.cancel?.();
      bearer = await this.tokens.renew(m.profile, bearer);
      res = await this.post(m, wire, body, bearer, signal);
    }
    if (!res.ok || !res.body) throw new Error(`proxy returned ${res.status}: ${(await res.text()).slice(0, ERROR_BODY_MAX)}`);
    return res;
  }

  /** open, but a refused connection starts the proxy, relists (its port may have moved) and retries once. */
  async openOrRecover(id, m, wire, body, signal) {
    try {
      return await this.open(m, wire, body, signal);
    } catch (err) {
      if (signal.aborted || !(err instanceof TypeError)) throw err; // fetch rejects with TypeError on network failure
      this.log(`${id}: proxy unreachable (${err.message}); starting it and retrying once`);
      await this.run(['gateway', 'proxy', '--restart']);
      this.listing = undefined;
      const fresh = (await this.ensure()).models.get(id) || m;
      return this.open(fresh, wire, body, signal);
    }
  }

  async provideLanguageModelChatResponse(model, messages, options, progress, token) {
    const m = (await this.ensure()).models.get(model.id); // any profile's model, enabled or not
    if (!m) throw new Error(`unknown model ${model.id}: refresh the model list`);
    const wire = WIRES[m.wire];
    if (!wire) throw new Error(`model ${model.id} has an unsupported wire: ${m.wire}`);
    const body = wire.request(m, messages, options);
    const abort = new AbortController();
    const sub = token && token.onCancellationRequested ? token.onCancellationRequested(() => abort.abort()) : undefined;
    try {
      const res = await this.openOrRecover(model.id, m, wire, body, abort.signal);
      for await (const part of wire.replies(sseEvents(res.body))) progress.report(part);
    } catch (err) {
      if (token && token.isCancellationRequested) return;
      this.log(`${model.id} failed: ${err.message}`);
      throw err;
    } finally {
      sub?.dispose?.();
    }
  }
}

module.exports = { VENDOR, WIRES, ENABLED_KEY, EMPTY_CACHE_MS, modelKey, providerBadge, ChatProvider, ProxyTokens, sseEvents };
