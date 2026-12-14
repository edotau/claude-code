// autocompact: triggers conversation compaction at three points, each at most once per cooldown:
//   context   — usage reaches 70% of the model's window
//   milestone — tests pass (clean test command with pass marker), short approval reply, or `/milestone` (>=25% floor)
//   refresh   — over 50 user/assistant messages and 30 minutes since compaction, reset, or `/handoff-mark`
// Loads via Host in Claude Code and `pi -e mods/autocompact/index.ts` in Pi using contracts from `../shared/pi`.
// Reports only; never blocks.

import {
  disposeAll,
  errorText,
  isObject,
  str,
  type Disposable,
  type Host,
  type SessionMetrics,
} from '../shared/host'
import { isPiExtensionAPI, type ExtensionAPI, type ExtensionContext } from '../shared/pi'

export const CONTEXT_PERCENT = 70
export const MILESTONE_FLOOR = 25
export const REFRESH_MESSAGES = 50
export const REFRESH_MS = 30 * 60 * 1000
export const COOLDOWN_MS = 2 * 60 * 1000
export const SETTLE_DELAY_MS = 50
const MAX_APPROVAL_CHARS = 120

const TEST_CMD = /\b(go test|make test|pytest|npm (run )?test|bun test|vitest|jest|cargo test)\b/
const PASS_MARK = /\b(ok\s|PASS\b|passed|0 failed)/
const ZERO_FAILED = /\b0\s+failed\b/gi
const FAIL_MARK = /\b(FAIL\b|failed|panic:|Error:)/
const APPROVAL = /\b(approved?|lgtm|looks good|ship it|go ahead)\b/i
const NEGATION_OR_QUESTION = /[?]|\b(not|no|don't|dont|doesn't|wait|hold)\b/i

export const CONSOLIDATE =
  'Consolidate learnings: decisions made and why, files changed, verified results, open items, and next step.'

export type Reason = 'context' | 'milestone' | 'refresh'

export type CompactCheck = {
  readonly pct: number | null
  readonly milestone: boolean
  readonly messages: number
  readonly elapsedMs: number
}

export const isApprovalPrompt = (text: string): boolean => {
  const trimmed = text.trim()
  if (trimmed === '' || trimmed.length > MAX_APPROVAL_CHARS) return false
  return APPROVAL.test(trimmed) && !NEGATION_OR_QUESTION.test(trimmed)
}

export const isPassingTestOutput = (out: string): boolean => {
  if (!PASS_MARK.test(out)) return false
  return !FAIL_MARK.test(out.replace(ZERO_FAILED, ''))
}

export const isPassingTestCommand = (cmd: string, out: string, isError: boolean): boolean =>
  !isError && TEST_CMD.test(cmd) && isPassingTestOutput(out)

export const dueReason = (state: CompactCheck): Reason | null => {
  if (state.pct !== null && state.pct >= CONTEXT_PERCENT) return 'context'
  if (state.milestone && state.pct !== null && state.pct >= MILESTONE_FLOOR) return 'milestone'
  if (state.messages > REFRESH_MESSAGES && state.elapsedMs > REFRESH_MS) return 'refresh'
  return null
}

const formatStatus = (
  enabled: boolean,
  pct: number | null,
  messages: number,
  milestone: boolean,
  lastRefresh: number,
  now: number,
): string => {
  const pctText = pct !== null ? `${Math.round(pct)}%` : '?'
  const mins = Math.max(0, Math.floor((now - lastRefresh) / 60_000))
  return (
    `autocompact: ${enabled ? 'on' : 'off'} · ctx ${pctText} (compact >=${CONTEXT_PERCENT}%, milestone >=${MILESTONE_FLOOR}%)` +
    ` · msgs ${messages}/${REFRESH_MESSAGES} · since refresh ${mins}m · milestone ${milestone ? 'flagged' : 'clear'}`
  )
}

const defaultContextWindow = (model: string): number => {
  const s = model.trim().toLowerCase()
  if (s === '') return 0
  if (s.includes('[1m]') || s.includes('(1m context)')) return 1_000_000
  const clean = s.replace(/^(?:databricks-|system\.ai\.)/, '').replace(/-high$/, '')
  if (/^claude-(?:fable|opus|sonnet|haiku)-5\b|^claude-(?:opus|sonnet)-4-[678]\b|^amazon-ergo\b/.test(clean)) {
    return 1_000_000
  }
  if (/^gpt-6\b/.test(clean)) return 1_050_000
  if (/^(?:gemini-[34]|kimi-k3|glm-5|qwen4)\b/.test(clean)) return 1_048_576
  if (/^gpt-5\b/.test(clean)) return 400_000
  if (/^qwen3-8\b/.test(clean)) return 262_144
  if (/^deepseek-v4\b/.test(clean)) return 131_072
  if (/^claude-haiku-4-5\b/.test(clean)) return 200_000
  return 0
}

const contextPercentOf = (ctx: ExtensionContext): number | null => {
  const u = ctx.getContextUsage()
  if (!u) return null
  if (typeof u.percent === 'number' && Number.isFinite(u.percent)) return u.percent
  const win = u.contextWindow || ctx.model?.contextWindow || defaultContextWindow(ctx.model?.id ?? '')
  return u.tokens != null && win > 0 ? (u.tokens / win) * 100 : null
}

const metricsPercentOf = (m: SessionMetrics, model = ''): number | null => {
  const win = m.contextWindow > 0 ? m.contextWindow : defaultContextWindow(model)
  if (m.contextTokens !== undefined && win > 0) {
    return (Math.max(0, m.contextTokens) / win) * 100
  }
  if (m.contextPercent !== undefined && Number.isFinite(m.contextPercent)) return m.contextPercent
  return null
}

const installPi = (pi: ExtensionAPI): void => {
  let enabled = true
  let messages = 0
  let lastRefresh = Date.now()
  let lastRun = 0
  let milestone = false
  let busy = false

  const reset = (): void => {
    messages = 0
    lastRefresh = Date.now()
    lastRun = Date.now()
    milestone = false
    busy = false
  }

  const run = (ctx: ExtensionContext, reason: Reason): void => {
    if (typeof ctx.compact !== 'function') return
    busy = true
    if (ctx.hasUI) ctx.ui.notify(`autocompact: ${reason}`, 'info')
    const onComplete = reset
    const onError = (err: { readonly message: string }): void => {
      busy = false
      if (ctx.hasUI) ctx.ui.notify(`autocompact failed: ${err.message}`, 'error')
    }
    try {
      ctx.compact(
        reason === 'context'
          ? { onComplete, onError }
          : { customInstructions: CONSOLIDATE, onComplete, onError },
      )
    } catch (err) {
      onError({ message: errorText(err) })
    }
  }

  pi.on('message_end', event => {
    const role = event.message?.role
    if (role === 'user') messages += 2
  })
  pi.on('session_start', reset)
  pi.on('session_tree', reset)
  pi.on('session_compact', reset)
  pi.on('session_compact_failed', () => {
    busy = false
  })
  pi.on('input', event => {
    if (typeof event.text === 'string' && isApprovalPrompt(event.text)) milestone = true
  })
  pi.on('tool_result', event => {
    if (event.toolName !== 'bash') return
    const cmd = str(event.input?.['command'])
    if (cmd === '') return
    const out = (event.content ?? []).map(c => c.text ?? '').join('\n')
    if (isPassingTestCommand(cmd, out, event.isError === true)) milestone = true
  })
  pi.on('agent_settled', (event, ctx) => {
    if (!enabled || event.aborted || busy || Date.now() - lastRun < COOLDOWN_MS) return
    if (typeof ctx.isIdle === 'function' && !ctx.isIdle()) return
    const reason = dueReason({
      pct: contextPercentOf(ctx),
      milestone,
      messages,
      elapsedMs: Date.now() - lastRefresh,
    })
    if (reason !== null) run(ctx, reason)
  })

  pi.registerCommand('handoff-mark', {
    description: 'Record that a handoff just happened (resets the refresh timer)',
    handler: (_args, ctx) => {
      messages = 0
      lastRefresh = Date.now()
      if (ctx.hasUI) ctx.ui.notify('autocompact: refresh timer reset', 'info')
    },
  })
  pi.registerCommand('milestone', {
    description: 'Mark a milestone; consolidates learnings once the agent settles',
    handler: (_args, ctx) => {
      milestone = true
      if (ctx.hasUI) ctx.ui.notify('autocompact: milestone flagged', 'info')
    },
  })
  pi.registerCommand('autocompact', {
    description: 'Show or toggle automatic context/milestone compaction',
    handler: (args, ctx) => {
      const word = args.trim().toLowerCase()
      if (word === 'on') enabled = true
      else if (word === 'off') enabled = false
      else if (word !== '' && word !== 'status') {
        if (ctx.hasUI) ctx.ui.notify('usage: /autocompact [status|on|off]', 'warning')
        return
      }
      if (ctx.hasUI) {
        ctx.ui.notify(formatStatus(enabled, contextPercentOf(ctx), messages, milestone, lastRefresh, Date.now()), 'info')
      }
    },
  })
}

const installHost = (host: Host): Disposable => {
  let enabled = true
  let contextPct: number | null = null
  let sessionModel = ''
  let messages = 0
  let lastRefresh = Date.now()
  let lastRun = 0
  let milestone = false
  let busy = false
  let disposed = false
  let turnActive = false
  let pendingTimer: Disposable | null = null

  const clearPending = (): void => {
    pendingTimer?.dispose()
    pendingTimer = null
  }

  const onMetrics = (m: SessionMetrics): void => {
    const pct = metricsPercentOf(m, sessionModel)
    if (pct !== null) contextPct = pct
  }

  void host.session
    .snapshot()
    .then(s => {
      if (!disposed) {
        sessionModel = s.model
        onMetrics(s.metrics)
      }
    })
    .catch(() => undefined)

  const measureSub = host.session.onMeasure(onMetrics)
  const resetSub = host.session.onReset(() => {
    clearPending()
    messages = 0
    lastRefresh = Date.now()
    lastRun = Date.now()
    milestone = false
    busy = false
    turnActive = false
  })
  const submitSub = host.prompt.onSubmit(text => {
    if (isApprovalPrompt(text)) milestone = true
    return undefined
  })
  const watchSub = host.tools.watch(call => {
    if (call.name !== 'Bash' || call.agentId !== undefined || !isObject(call.input)) return
    const cmd = str(call.input['command'])
    if (cmd === '' || !TEST_CMD.test(cmd)) return
    return out => {
      if (!out.background && isPassingTestCommand(cmd, out.text, out.isError === true)) milestone = true
    }
  })

  const runCompact = (): void => {
    if (disposed || busy || turnActive || !enabled || Date.now() - lastRun < COOLDOWN_MS) return
    const reason = dueReason({
      pct: contextPct,
      milestone,
      messages,
      elapsedMs: Date.now() - lastRefresh,
    })
    if (reason === null) return
    busy = true
    void host.session
      .compact(reason === 'context' ? undefined : CONSOLIDATE)
      .then(compacted => {
        busy = false
        if (disposed || !compacted) return
        const now = Date.now()
        lastRun = now
        lastRefresh = now
        messages = 0
        milestone = false
        host.ui.notify(`autocompact: ${reason}`)
      })
      .catch(() => {
        busy = false
      })
  }

  const turnStartSub = host.session.onTurnStart?.(() => {
    turnActive = true
  })
  const turnSub = host.session.onTurnComplete(() => {
    turnActive = false
    messages += 2
    if (!enabled || busy || disposed || Date.now() - lastRun < COOLDOWN_MS) return
    const reason = dueReason({
      pct: contextPct,
      milestone,
      messages,
      elapsedMs: Date.now() - lastRefresh,
    })
    if (reason === null) return
    clearPending()
    // Defer off `turn.complete` so `$.session.compact` runs cleanly between turns.
    pendingTimer = host.timers.after(SETTLE_DELAY_MS, () => {
      pendingTimer = null
      runCompact()
    })
  })

  const handoffCmd = host.commands.register(
    {
      name: 'handoff-mark',
      description: 'Record that a handoff just happened (resets the refresh timer)',
    },
    async () => {
      clearPending()
      messages = 0
      lastRefresh = Date.now()
      return { text: 'autocompact: refresh timer reset' }
    },
  )
  const milestoneCmd = host.commands.register(
    {
      name: 'milestone',
      description: 'Mark a milestone; consolidates learnings after the next completed turn',
    },
    async () => {
      milestone = true
      return { text: 'autocompact: milestone flagged' }
    },
  )
  const statusCmd = host.commands.register(
    {
      name: 'autocompact',
      description: 'Show or toggle automatic context/milestone compaction',
      argumentHint: '[status|on|off]',
    },
    async args => {
      const word = args.trim().toLowerCase()
      if (word === 'on') enabled = true
      else if (word === 'off') {
        enabled = false
        clearPending()
      } else if (word !== '' && word !== 'status') return { text: 'usage: /autocompact [status|on|off]' }
      return { text: formatStatus(enabled, contextPct, messages, milestone, lastRefresh, Date.now()) }
    },
  )

  return disposeAll([
    measureSub,
    resetSub,
    submitSub,
    watchSub,
    ...(turnStartSub !== undefined ? [turnStartSub] : []),
    turnSub,
    handoffCmd,
    milestoneCmd,
    statusCmd,
    {
      dispose: () => {
        disposed = true
        clearPending()
      },
    },
  ])
}

export function autocompact(host: Host): Disposable
export function autocompact(pi: ExtensionAPI): void
export function autocompact(target: Host | ExtensionAPI): Disposable | void {
  if (isPiExtensionAPI(target)) {
    installPi(target)
    return
  }
  return installHost(target)
}

export default autocompact
