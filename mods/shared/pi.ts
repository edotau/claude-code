// Local zero-dependency TypeScript contracts for Pi 1.6.0 extensions (`@earendil-works/pi-coding-agent` /
// legacy `@mariozechner/pi-coding-agent`) and the unified `@earendil-works/pi-ai` `streamSimple`/`completeSimple`
// interface. Kept in `mods/shared` so `mods/` type-checks with no npm packages and runs directly via `pi -e`.

export type PiReasoningLevel = 'minimal' | 'low' | 'medium' | 'high' | 'xhigh' | 'max'

export type PiAbortSignal = {
  readonly aborted: boolean
  readonly reason?: unknown
}

export type PiModel = {
  readonly id: string
  readonly name?: string | undefined
  readonly provider?: string | undefined
  readonly api?: string | undefined
  readonly reasoning?: boolean | undefined
  readonly contextWindow?: number | undefined
  readonly maxTokens?: number | undefined
}

export type PiTextBlock = {
  readonly type: 'text'
  readonly text: string
}

export type PiThinkingBlock = {
  readonly type: 'thinking'
  readonly thinking: string
}

export type PiToolCallBlock = {
  readonly type: 'toolCall'
  readonly id?: string | undefined
  readonly name: string
  readonly arguments?: Readonly<Record<string, unknown>> | undefined
}

export type PiContentBlock =
  | PiTextBlock
  | PiThinkingBlock
  | PiToolCallBlock
  | { readonly type: string; readonly [key: string]: unknown }

export type PiMessage = {
  readonly role: string
  readonly content: string | readonly PiContentBlock[]
  readonly timestamp?: number | undefined
}

export type PiLlmContext = {
  readonly systemPrompt?: string | undefined
  readonly messages: readonly PiMessage[]
  readonly tools?: readonly Readonly<Record<string, unknown>>[] | undefined
}

export type PiSimpleOptions = {
  readonly reasoning?: PiReasoningLevel | undefined
  readonly maxTokens?: number | undefined
  readonly temperature?: number | undefined
  readonly signal?: PiAbortSignal | undefined
  readonly sessionId?: string | undefined
  readonly cacheRetention?: 'none' | 'short' | 'long' | undefined
}

export type PiUsage = {
  readonly input?: number | undefined
  readonly output?: number | undefined
  readonly cacheRead?: number | undefined
  readonly cacheWrite?: number | undefined
  readonly totalTokens?: number | undefined
}

export type PiAssistantMessage = {
  readonly role?: 'assistant' | undefined
  readonly content: readonly PiContentBlock[]
  readonly stopReason?: string | undefined
  readonly usage?: PiUsage | undefined
  readonly errorMessage?: string | undefined
}

export type PiStreamEvent = {
  readonly type: string
  readonly delta?: string | undefined
  readonly partial?: PiAssistantMessage | undefined
}

export type PiAssistantEventStream = AsyncIterable<PiStreamEvent> & {
  result(): Promise<PiAssistantMessage>
}

export type PiModelRegistry = {
  find(provider: string, id: string): PiModel | undefined
  getModel?(provider: string, id: string): PiModel | undefined
  getAvailable?(): readonly PiModel[]
  hasConfiguredAuth?(model: PiModel): boolean
  streamSimple(model: PiModel, context: PiLlmContext, options?: PiSimpleOptions): PiAssistantEventStream
  completeSimple?(model: PiModel, context: PiLlmContext, options?: PiSimpleOptions): Promise<PiAssistantMessage>
  complete(
    model: PiModel,
    context: PiLlmContext,
    options?: Readonly<Record<string, unknown>>,
  ): Promise<PiAssistantMessage>
}

// Unified helper over `@earendil-works/pi-ai` `completeSimple` / `streamSimple` with fallback to `complete`.
export const completeSimple = (
  registry: PiModelRegistry,
  model: PiModel,
  context: PiLlmContext,
  options?: PiSimpleOptions,
): Promise<PiAssistantMessage> => {
  if (typeof registry.completeSimple === 'function') return registry.completeSimple(model, context, options)
  if (typeof registry.streamSimple === 'function') return registry.streamSimple(model, context, options).result()
  return registry.complete(model, context, options)
}

export const assistantText = (message: PiAssistantMessage): string => {
  const parts: string[] = []
  for (let i = 0; i < message.content.length; i++) {
    const block = message.content[i]
    if (block !== undefined && block.type === 'text' && typeof block['text'] === 'string') {
      parts.push(block['text'])
    }
  }
  return parts.join('\n')
}

export type PiContextUsage = {
  readonly tokens?: number | null | undefined
  readonly contextWindow?: number | undefined
  readonly percent?: number | null | undefined
}

export type PiCompactOptions = {
  readonly customInstructions?: string | undefined
  readonly onComplete?: ((result?: unknown) => void) | undefined
  readonly onError?: ((error: { readonly message: string }) => void) | undefined
}

export type PiUI = {
  notify(message: string, level?: 'info' | 'warning' | 'error'): void
  setStatus?(key: string, text: string | undefined): void
  setWidget?(key: string, lines: readonly string[] | undefined): void
}

export interface ExtensionContext {
  readonly hasUI: boolean
  readonly mode?: 'tui' | 'rpc' | 'json' | 'print' | undefined
  readonly cwd: string
  readonly model?: PiModel | undefined
  readonly thinkingLevel?: string | undefined
  readonly modelRegistry?: PiModelRegistry | undefined
  readonly signal?: PiAbortSignal | undefined
  readonly ui: PiUI
  isIdle(): boolean
  hasPendingMessages?(): boolean
  getContextUsage(): PiContextUsage | undefined
  compact(options?: PiCompactOptions): void
}

export type PiMessageEndEvent = {
  readonly message?: { readonly role?: string | undefined } | undefined
}

export type PiInputEvent = {
  readonly text?: string | undefined
}

export type PiToolResultEvent = {
  readonly toolName?: string | undefined
  readonly toolCallId?: string | undefined
  readonly isError?: boolean | undefined
  readonly input?: Readonly<Record<string, unknown>> | undefined
  readonly content?: readonly { readonly type?: string | undefined; readonly text?: string | undefined }[] | undefined
}

export type PiAgentSettledEvent = {
  readonly aborted?: boolean | undefined
}

export type PiCompactEvent = {
  readonly reason?: 'manual' | 'threshold' | 'overflow' | undefined
  readonly willRetry?: boolean | undefined
  readonly aborted?: boolean | undefined
  readonly errorMessage?: string | undefined
}

export type PiToolCallEvent = {
  readonly toolName: string
  readonly toolCallId?: string | undefined
  readonly input: Record<string, unknown>
}

export type PiToolCallVerdict = { readonly block: true; readonly reason: string }

export type PiBeforeAgentStartEvent = {
  readonly systemPrompt: string
}

export type PiProviderHeadersEvent = {
  readonly headers: Record<string, string>
}

export type PiTurnStartEvent = {
  readonly turnIndex?: number | undefined
}

export type PiSessionEntry = {
  readonly type: string
  readonly customType?: string | undefined
  readonly content?: string | undefined
  readonly display?: boolean | undefined
}

export type PiTurnEndEvent = {
  readonly turnIndex?: number | undefined
  readonly toolResults?: readonly unknown[] | undefined
  readonly entries?: readonly PiSessionEntry[] | undefined
}

export type PiEventMap = {
  readonly session_start: Readonly<Record<string, unknown>>
  readonly session_before_compact: Readonly<Record<string, unknown>>
  readonly session_compact: PiCompactEvent
  readonly session_compact_failed: PiCompactEvent
  readonly session_tree: Readonly<Record<string, unknown>>
  readonly session_shutdown: Readonly<Record<string, unknown>>
  readonly input: PiInputEvent
  readonly message_end: PiMessageEndEvent
  readonly tool_result: PiToolResultEvent
  readonly turn_start: PiTurnStartEvent
  readonly turn_end: PiTurnEndEvent
  readonly tool_call: PiToolCallEvent
  readonly before_agent_start: PiBeforeAgentStartEvent
  readonly before_provider_headers: PiProviderHeadersEvent
  readonly agent_settled: PiAgentSettledEvent
}

export type PiCommandSpec = {
  readonly description: string
  readonly handler: (args: string, ctx: ExtensionContext) => Promise<void> | void
}

export type PiToolContent = {
  readonly type: 'text'
  readonly text: string
}

export type PiToolResult = {
  readonly content: readonly PiToolContent[]
  readonly isError?: boolean | undefined
  readonly details?: unknown
  readonly terminate?: boolean | undefined
}

export type PiToolDefinition = {
  readonly name: string
  readonly label?: string | undefined
  readonly description: string
  readonly promptSnippet?: string | undefined
  readonly promptGuidelines?: readonly string[] | undefined
  readonly parameters: Readonly<Record<string, unknown>>
  execute(
    id: string,
    params: Readonly<Record<string, unknown>>,
    signal?: PiAbortSignal,
    onUpdate?: unknown,
    ctx?: Pick<ExtensionContext, 'cwd'>,
  ): Promise<PiToolResult> | PiToolResult
}

export type PiModelRef = {
  readonly provider: string
  readonly model: string
}

export type PiProviderModel = {
  readonly id: string
  readonly name?: string | undefined
  readonly reasoning?: boolean | undefined
  readonly contextWindow?: number | undefined
  readonly maxTokens?: number | undefined
}

export type PiProviderConfig = {
  readonly api: string
  readonly baseUrl?: string | undefined
  readonly apiKey?: string | undefined
  readonly models: readonly PiProviderModel[]
  readonly streamSimple?:
    | ((model: PiModel, context: PiLlmContext, options?: PiSimpleOptions) => PiAssistantEventStream)
    | undefined
}

export type PiVirtualModelSpec = {
  readonly id: string
  readonly name?: string | undefined
  readonly phase: string
  readonly phases: Readonly<Record<string, PiModelRef>>
  readonly compaction?: PiModelRef | undefined
}

export type PiCompactRoute = {
  readonly model?: PiModelRef | undefined
}

export interface ExtensionAPI {
  on<K extends keyof PiEventMap>(
    event: K,
    handler: (event: PiEventMap[K], ctx: ExtensionContext) => Promise<unknown> | unknown,
  ): void
  on(event: string, handler: (event: unknown, ctx: ExtensionContext) => Promise<unknown> | unknown): void
  registerCommand(name: string, spec: PiCommandSpec): void
  registerTool(definition: PiToolDefinition): void
  registerProvider(name: string, config: PiProviderConfig): void
  registerVirtualModel?(spec: PiVirtualModelSpec): void
  setVirtualPhase?(id: string, phase: string): boolean | void
  getActiveTools(): readonly string[]
  setActiveTools(names: readonly string[]): void
}

// Runtime guard distinguishing Pi's `ExtensionAPI` from the Claude Code mod `Host`.
export const isPiExtensionAPI = (value: unknown): value is ExtensionAPI =>
  value !== null &&
  typeof value === 'object' &&
  !('session' in value) &&
  typeof (value as { readonly on?: unknown }).on === 'function' &&
  typeof (value as { readonly registerCommand?: unknown }).registerCommand === 'function'
