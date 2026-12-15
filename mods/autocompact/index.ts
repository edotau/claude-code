import { disposeAll, errorText, type Disposable, type Host } from '../shared/host'
import { isPiExtensionAPI, type ExtensionAPI, type ExtensionContext } from '../shared/pi'

export const SETTLE_DELAY_MS = 50

export const CONSOLIDATE =
  'Consolidate learnings: decisions made and why, files changed, verified results, open items, and next step.'

export const STATUS =
  "autocompact: size-based compaction is the host's own (Claude Code: autoCompactWindow × CLAUDE_AUTOCOMPACT_PCT_OVERRIDE)" +
  '; /milestone consolidates after the current turn'

const statusText = (milestone: boolean): string => `${STATUS} · milestone ${milestone ? 'flagged' : 'clear'}`

const installPi = (pi: ExtensionAPI): void => {
  let milestone = false
  let busy = false

  const run = (ctx: ExtensionContext): void => {
    if (typeof ctx.compact !== 'function') return
    busy = true
    if (ctx.hasUI) ctx.ui.notify('autocompact: milestone', 'info')
    const onComplete = (): void => {
      busy = false
      milestone = false
    }
    const onError = (err: { readonly message: string }): void => {
      busy = false
      if (ctx.hasUI) ctx.ui.notify(`autocompact failed: ${err.message}`, 'error')
    }
    try {
      ctx.compact({ customInstructions: CONSOLIDATE, onComplete, onError })
    } catch (err) {
      onError({ message: errorText(err) })
    }
  }

  pi.on('session_compact', () => {
    milestone = false
    busy = false
  })
  pi.on('session_compact_failed', () => {
    busy = false
  })
  pi.on('agent_settled', (event, ctx) => {
    if (!milestone || event.aborted || busy) return
    if (typeof ctx.isIdle === 'function' && !ctx.isIdle()) return
    run(ctx)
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
      if (ctx.hasUI) ctx.ui.notify(statusText(milestone), 'info')
    },
  })
}

const installHost = (host: Host): Disposable => {
  let milestone = false
  let busy = false
  let disposed = false
  let pendingTimer: Disposable | null = null

  const clearPending = (): void => {
    pendingTimer?.dispose()
    pendingTimer = null
  }

  const runCompact = (): void => {
    if (disposed || busy || !milestone) return
    busy = true
    void host.session
      .compact(CONSOLIDATE)
      .then(compacted => {
        busy = false
        if (disposed || !compacted) return
        milestone = false
        host.ui.notify('autocompact: milestone')
      })
      .catch(() => {
        busy = false
      })
  }

  const resetSub = host.session.onReset(() => {
    clearPending()
    milestone = false
    busy = false
  })
  const turnSub = host.session.onTurnComplete(() => {
    if (!milestone || busy || disposed) return
    clearPending()
    pendingTimer = host.timers.after(SETTLE_DELAY_MS, () => {
      pendingTimer = null
      runCompact()
    })
  })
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
    { name: 'autocompact', description: 'Show how compaction is triggered' },
    async () => ({ text: statusText(milestone) }),
  )

  return disposeAll([
    resetSub,
    turnSub,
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

// autocompact runs /milestone consolidation after a turn; size-based compaction stays the host's own.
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
