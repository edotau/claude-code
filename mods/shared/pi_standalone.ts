// The extension an interactive Pi session loads; `claude-code agents sync` copies it with the units it imports.
import autocompact from '../autocompact/index'
import type { ExtensionAPI, ExtensionContext, PiToolCallEvent, PiToolResultEvent } from './pi'
import { installPiDagFlow } from './pi_dag'
import { HarnessIPCClient, harnessEnv, ipcSocketPath, recordOf } from './pi_ipc'
import { nodeSocketTransport } from './pi_net'
import { installPiTools } from './pi_tools'
import { hookContext, reasonOf, textOfResult } from './pi_turn'

type Reply = Readonly<Record<string, unknown>>

const HOOK_TIMEOUT_MS = 5_000
const MAX_PENDING_NOTES = 256

const ownerPid = (): number | undefined => (globalThis as { process?: { pid?: number } }).process?.pid

const trimSlash = (value: string): string => value.replace(/\/+$/, '')

const daemonSocket = (): string => {
  const env = harnessEnv()
  const cfg = (env['CLAUDE_CONFIG_DIR'] ?? '').trim()
  if (cfg !== '') return `${trimSlash(cfg)}/state/ipc.sock`
  const home = (env['HOME'] ?? env['USERPROFILE'] ?? '').trim()
  return home === '' ? '' : `${trimSlash(home)}/.claude/state/ipc.sock`
}

const callDaemonHook = async (
  client: HarnessIPCClient,
  event: string,
  payload: Reply,
  ctx: ExtensionContext,
): Promise<Reply> => {
  const args = {
    agent: 'pi',
    event,
    payload: { hook_event_name: event, session_id: '', cwd: ctx.cwd, ...payload },
    timeout_ms: HOOK_TIMEOUT_MS,
    owner_pid: ownerPid(),
  }
  try {
    return recordOf(await client.call('hook', args, HOOK_TIMEOUT_MS))
  } catch {
    return {}
  }
}

const rememberNote = (pending: Map<string, string>, id: string, note: string): void => {
  if (pending.size >= MAX_PENDING_NOTES) {
    const oldest = pending.keys().next().value
    if (oldest !== undefined) pending.delete(oldest)
  }
  pending.set(id, note)
}

const mergedResultContent = (
  event: PiToolResultEvent,
  mergedText: string,
): { readonly type?: string | undefined; readonly text?: string | undefined }[] => {
  const extras = (event.content ?? []).filter(part => part.type !== 'text')
  return [{ type: 'text', text: mergedText }, ...extras]
}

const installInteractiveHooks = (pi: ExtensionAPI, client: HarnessIPCClient): void => {
  const pending = new Map<string, string>()
  pi.on('session_start', () => {
    pending.clear()
  })
  pi.on('session_shutdown', () => {
    pending.clear()
    client.close()
  })
  pi.on('tool_call', async (event: PiToolCallEvent, ctx: ExtensionContext) => {
    const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input }
    const reply = await callDaemonHook(client, 'PreToolUse', call, ctx)
    const out = recordOf(reply['hookSpecificOutput'])
    if (out['permissionDecision'] === 'deny' || out['permissionDecision'] === 'ask') {
      return { block: true, reason: reasonOf(reply) }
    }
    const updated = out['updatedInput']
    if (updated !== null && typeof updated === 'object' && !Array.isArray(updated) && event.input !== null && typeof event.input === 'object') {
      for (const key of Object.keys(event.input)) delete event.input[key]
      Object.assign(event.input, updated)
    }
    const note = hookContext(reply)
    if (note !== '' && event.toolCallId !== undefined) rememberNote(pending, event.toolCallId, note)
    return undefined
  })
  pi.on('tool_result', async (event: PiToolResultEvent, ctx: ExtensionContext) => {
    const text = textOfResult(event)
    const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input }
    const reply =
      event.isError === true
        ? await callDaemonHook(client, 'PostToolUseFailure', { ...call, error: text }, ctx)
        : await callDaemonHook(client, 'PostToolUse', { ...call, tool_response: text }, ctx)
    const masked = recordOf(reply['hookSpecificOutput'])['updatedToolOutput']
    const id = event.toolCallId
    const pre = id === undefined ? '' : (pending.get(id) ?? '')
    if (id !== undefined) pending.delete(id)
    const extra = [pre, hookContext(reply)].filter(note => note !== '').join('\n\n')
    if (typeof masked !== 'string' && extra === '') return undefined
    const body = typeof masked === 'string' ? masked : text
    return { content: mergedResultContent(event, [body, extra].filter(part => part !== '').join('\n\n')) }
  })
}

/** Loads the Pi halves of the mods; a pooled worker already has its tools and hooks over its own socket. */
export default function harness(pi: ExtensionAPI): void {
  installPiDagFlow(pi)
  autocompact(pi)
  if (ipcSocketPath() !== '') return
  const client = new HarnessIPCClient({ path: daemonSocket(), transport: nodeSocketTransport })
  installPiTools(pi, client)
  installInteractiveHooks(pi, client)
}
