package install

import (
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const piStandaloneExtEntry = `import os from 'node:os'
import path from 'node:path'
import type { ExtensionAPI, ExtensionContext, PiToolCallEvent, PiToolResultEvent } from './pi'
import { installPiDagFlow } from './pi_dag'
import { HarnessIPCClient, ipcSocketPath, recordOf } from './pi_ipc'
import { nodeSocketTransport } from './pi_net'
import { installPiTools } from './pi_tools'

const CONSOLIDATE =
  'Consolidate learnings: decisions made and why, files changed, verified results, open items, and next step.'

const hookContext = (reply: Readonly<Record<string, unknown>>): string =>
  [reply['systemMessage'], recordOf(reply['hookSpecificOutput'])['additionalContext']]
    .filter((t): t is string => typeof t === 'string' && t.trim() !== '' && !t.startsWith('rewrite: wrapped '))
    .map(t => t.trim())
    .join('\n\n')

const resultText = (event: PiToolResultEvent): string =>
  (event.content ?? [])
    .filter(part => part.type === 'text' && typeof part.text === 'string')
    .map(part => part.text ?? '')
    .join('\n')

const installMilestone = (pi: ExtensionAPI): void => {
  let milestone = false
  let busy = false
  pi.on('session_compact', () => {
    milestone = false
    busy = false
  })
  pi.on('session_compact_failed', () => {
    busy = false
  })
  pi.on('agent_settled', (event, ctx) => {
    if (!milestone || event.aborted || busy || typeof ctx.compact !== 'function') return
    if (typeof ctx.isIdle === 'function' && !ctx.isIdle()) return
    busy = true
    if (ctx.hasUI) ctx.ui.notify('autocompact: milestone', 'info')
    try {
      ctx.compact({
        customInstructions: CONSOLIDATE,
        onComplete: () => {
          busy = false
          milestone = false
        },
        onError: err => {
          busy = false
          if (ctx.hasUI) ctx.ui.notify('autocompact failed: ' + err.message, 'error')
        },
      })
    } catch {
      busy = false
    }
  })
  pi.registerCommand('milestone', {
    description: 'Mark a milestone; consolidates learnings once the agent settles',
    handler: (_args, ctx) => {
      milestone = true
      if (ctx.hasUI) ctx.ui.notify('autocompact: milestone flagged', 'info')
    },
  })
  pi.registerCommand('autocompact', {
    description: 'Show how compaction is triggered',
    handler: (_args, ctx) => {
      if (ctx.hasUI) ctx.ui.notify('autocompact · milestone ' + (milestone ? 'flagged' : 'clear'), 'info')
    },
  })
}

const callDaemonHook = async (
  client: HarnessIPCClient,
  event: string,
  payload: Readonly<Record<string, unknown>>,
  ctx: ExtensionContext,
  timeoutMs: number,
): Promise<Readonly<Record<string, unknown>>> => {
  try {
    return recordOf(
      await client.call(
        'hook',
        {
          agent: 'pi',
          event,
          payload: { hook_event_name: event, session_id: '', cwd: ctx.cwd, ...payload },
          timeout_ms: timeoutMs,
          owner_pid: process.pid,
        },
        timeoutMs,
      ),
    )
  } catch {
    return {}
  }
}

const installInteractiveHooks = (pi: ExtensionAPI, client: HarnessIPCClient): void => {
  const pending = new Map<string, string>()
  pi.on('tool_call', async (event: PiToolCallEvent, ctx: ExtensionContext) => {
    const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input }
    const reply = await callDaemonHook(client, 'PreToolUse', call, ctx, 5_000)
    const out = recordOf(reply['hookSpecificOutput'])
    if (out['permissionDecision'] === 'deny' || out['permissionDecision'] === 'ask') {
      const reason = typeof out['permissionDecisionReason'] === 'string' && out['permissionDecisionReason'] !== ''
        ? out['permissionDecisionReason']
        : 'denied by settings.json'
      return { block: true, reason }
    }
    const updated = out['updatedInput']
    if (updated !== null && typeof updated === 'object') {
      for (const key of Object.keys(event.input)) delete event.input[key]
      Object.assign(event.input, updated)
    }
    const note = hookContext(reply)
    if (note !== '' && event.toolCallId !== undefined) pending.set(event.toolCallId, note)
    return undefined
  })
  pi.on('tool_result', async (event: PiToolResultEvent, ctx: ExtensionContext) => {
    const text = resultText(event)
    const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input }
    const reply =
      event.isError === true
        ? await callDaemonHook(client, 'PostToolUseFailure', { ...call, error: text }, ctx, 5_000)
        : await callDaemonHook(client, 'PostToolUse', { ...call, tool_response: text }, ctx, 5_000)
    const masked = recordOf(reply['hookSpecificOutput'])['updatedToolOutput']
    const id = event.toolCallId
    const pre = id === undefined ? '' : (pending.get(id) ?? '')
    if (id !== undefined) pending.delete(id)
    const extra = [pre, hookContext(reply)].filter(note => note !== '').join('\n\n')
    if (typeof masked !== 'string' && extra === '') return undefined
    const body = typeof masked === 'string' ? masked : text
    return { content: [{ type: 'text', text: extra === '' ? body : body === '' ? extra : body + '\n\n' + extra }] }
  })
}

export default function harness(pi: ExtensionAPI): void {
  installPiDagFlow(pi)
  installMilestone(pi)
  if (ipcSocketPath() !== '') return
  const sock = path.join(os.homedir(), '.claude', 'state', 'ipc.sock')
  const client = new HarnessIPCClient({ path: sock, transport: nodeSocketTransport })
  installPiTools(pi, client)
  installInteractiveHooks(pi, client)
}
`

const piMinimalExtEntry = "import type { ExtensionAPI } from './pi'\n" +
	"import { installPiDagFlow } from './pi_dag'\n\n" +
	"export default function harness(pi: ExtensionAPI): void {\n" +
	"  installPiDagFlow(pi)\n" +
	"}\n"

func syncPiExtension(o Options, root string, dryRun bool) []Step {
	piDir := paths.PiDir()
	srcDir := filepath.Join(root, "mods", "shared")
	if !fsx.DirExists(piDir) || !fsx.DirExists(srcDir) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(srcDir, "pi_dag.ts")); err != nil {
		return nil
	}
	files := []string{"pi.ts", "pi_dag.ts"}
	entry := piMinimalExtEntry
	fullFiles := []string{"pi.ts", "pi_dag.ts", "pi_ipc.ts", "pi_net.ts", "pi_tools.ts", "host.ts"}
	if allExist(srcDir, fullFiles) {
		files, entry = fullFiles, piStandaloneExtEntry
	}
	dstDir := filepath.Join(piDir, "extensions", "claude-code-harness")
	var steps []Step
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			steps = append(steps, Step{Name: "pi-extension", Path: filepath.Join(dstDir, name), Status: Failed, Reason: err.Error()})
			continue
		}
		steps = append(steps, writeProjectedFile(o, "pi-extension", filepath.Join(dstDir, name), raw, dryRun))
	}
	return append(steps, writeProjectedFile(o, "pi-extension", filepath.Join(dstDir, "index.ts"), []byte(entry), dryRun))
}

func allExist(dir string, names []string) bool {
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			return false
		}
	}
	return true
}
