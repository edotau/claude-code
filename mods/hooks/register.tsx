// The Claude Code binding for the mods: builds each mod's Host (../shared/host.ts); the only importer of 'claude-code'.

import { atom, read, update } from 'claude-code'
import type { EngineInterface, Register, RenderInput, UiKeyInput } from 'claude-code'

import agentsChat from '../agents-chat/index'
import autocompact from '../autocompact/index'
import codemode from '../codemode/index'
import dagFlow from '../dag-flow/index'
import dispatchSpawn from '../dispatch-spawn/index'
import imagePeek from '../image-peek/index'
import slashUsage from '../slash-usage/index'
import statusline from '../statusline/index'
import { decodeBase64, encodeBase64, joinBytes } from '../shared/base64'
import type {
  AgentRowLine, AgentSpawnReceipt, BytesOptions, BytesResult, ChatroomPane, ChatroomView, CommandUsage,
  DispatchBand, DispatchDetail, DispatchView, Disposable, Host, Mod, Picture, ProcessResult, PromptComposer,
  PromptContextBlock, RunOptions, Runner, StreamHandle, SubmitContext, ToolOfferRule, Tools, View,
} from '../shared/host'
import {
  agentRowLabelOf,
  attachedContexts,
  bandLinesOf,
  callOf,
  clipCells,
  compactedTree,
  STEP_GLYPH,
  dispatchFallbackLines,
  dispatchWindow,
  errorText,
  fitCells,
  formatDispatchRow,
  labelOf,
  metricsOf,
  noteDimmed,
  notificationTaskId,
  notifyState,
  renderStatusText,
  resultLinesOf,
  rewritten,
  rewrittenAsync,
  rewrittenCall,
  shouldDim,
  tellAll,
  watchCall,
  withKey,
} from '../shared/host'
import type { AgentRows, Bands } from '../types'

const bands = atom({ plugin: 'harness-mods', key: 'bands' } as const, {} as Bands)
const agentRows = atom({ plugin: 'harness-mods', key: 'agentRows' } as const, {} as AgentRows)

// The mods this plugin loads, in load order, each under the name its start failure is reported by.
const MODS: readonly (readonly [string, Mod])[] = [
  ['statusline', statusline],
  ['dispatch-spawn', dispatchSpawn],
  ['agents-chat', agentsChat],
  ['codemode', codemode],
  ['dag-flow', dagFlow],
  ['slash-usage', slashUsage],
  ['image-peek', imagePeek],
  ['autocompact', autocompact],
]

// Execution mods loaded in both interactive and non-interactive (-p / SDK) sessions; neither starts poll timers.
const ALWAYS_ON_MODS: ReadonlySet<string> = new Set(['codemode', 'dag-flow'])

// Ends that leave the process and this plugin running (a new conversation follows), so the mods stay loaded.
const KEEP_ON_END: ReadonlySet<string> = new Set(['clear', 'resume', 'logout'])

const PICTURE_PANE = 'image-peek'
const CHATROOM_PANE = 'chatroom'
const DIMMED_PREVIEW_LINES = 3

const childInit = (options: RunOptions): { cwd?: string; env?: Record<string, string> } => ({
  ...(options.cwd !== undefined ? { cwd: options.cwd } : {}),
  ...(options.env !== undefined ? { env: { ...options.env } } : {}),
})

const run = async ($: EngineInterface, argv: readonly string[], options: RunOptions = {}): Promise<ProcessResult> => {
  const ran = await $.process.run(argv, {
    ...childInit(options),
    ...(options.stdin !== undefined ? { stdin: options.stdin } : {}),
    ...(options.timeoutMs !== undefined ? { timeoutMs: options.timeoutMs } : {}),
  })
  return { exitCode: ran.exitCode, stdout: ran.stdout, stderr: ran.stderr }
}

// A long-running child as stdout lines, held by token so cancel closes it directly.
const stream = ($: EngineInterface, argv: readonly string[], options: RunOptions = {}): StreamHandle => {
  const opened = $.process.open({ argv, ...childInit(options) })
  let stderr = ''
  let exitCode = 1
  let ended = (): void => undefined
  const finished = new Promise<void>(resolve => (ended = resolve))
  async function* lines(): AsyncGenerator<string> {
    let tail = ''
    try {
      const { token } = await opened
      if (options.stdin !== undefined) await $.process.send({ token, text: options.stdin })
      await $.process.end({ token })
      for (;;) {
        const piece = await $.process.read({ token })
        if ('exit' in piece) {
          exitCode = piece.exit.code ?? 1
          break
        }
        if (!('text' in piece)) continue
        if (piece.stream === 'stderr') {
          stderr += piece.text
          continue
        }
        tail += piece.text
        let at = tail.indexOf('\n')
        while (at >= 0) {
          yield tail.slice(0, at)
          tail = tail.slice(at + 1)
          at = tail.indexOf('\n')
        }
      }
      if (tail !== '') yield tail
    } finally {
      ended()
    }
  }
  return {
    lines: lines(),
    done: finished.then(() => ({ exitCode, stdout: '', stderr })),
    cancel: () =>
      void opened
        .then(({ token }) =>
          $.process.signal({ token, signal: 'SIGTERM', to: 'child' }).catch(() => $.process.close({ token })),
        )
        .catch(() => undefined),
  }
}

// A child's stdout as bytes; past `maxBytes` the child is closed and the result says it was cut.
const bytes = async ($: EngineInterface, argv: readonly string[], options: BytesOptions = {}): Promise<BytesResult> => {
  const max = options.maxBytes ?? Number.MAX_SAFE_INTEGER
  const { token } = await $.process.open({ argv })
  const close = (): void => void $.process.close({ token }).catch(() => undefined)
  const timer = $.clock.after(options.timeoutMs ?? 30_000, close)
  const parts: Uint8Array[] = []
  let size = 0
  try {
    await $.process.end({ token })
    for (;;) {
      const piece = await $.process.read({ token, as: 'bytes' })
      if ('exit' in piece) return { exitCode: piece.exit.code ?? 1, bytes: joinBytes(parts), isCut: false }
      if (!('base64' in piece) || piece.stream !== 'stdout') continue
      const part = decodeBase64(piece.base64)
      size += part.length
      if (size > max) {
        close()
        return { exitCode: 1, bytes: new Uint8Array(0), isCut: true }
      }
      parts.push(part)
    }
  } finally {
    timer.cancel()
  }
}

// Every variable a mod reads; the engine refuses a non-literal name, so each entry spells its own call.
const envOf = ($: EngineInterface): ReadonlyMap<string, () => Promise<string | undefined>> =>
  new Map([
    ['CLAUDE_CODE_BIN', () => $.env.get('CLAUDE_CODE_BIN')],
    ['CLAUDE_CODE_AGENT', () => $.env.get('CLAUDE_CODE_AGENT')],
    ['CLAUDE_CODE_PLUGIN_DIRS', () => $.env.get('CLAUDE_CODE_PLUGIN_DIRS')],
    ['CLAUDE_CODE_RTK_REWRITE', () => $.env.get('CLAUDE_CODE_RTK_REWRITE')],
    ['CLAUDE_CODE_SIMPLE', () => $.env.get('CLAUDE_CODE_SIMPLE')],
    ['CLAUDE_CODE_DISABLE_ATTACHMENTS', () => $.env.get('CLAUDE_CODE_DISABLE_ATTACHMENTS')],
    ['CODEMODE', () => $.env.get('CODEMODE')],
    ['TMPDIR', () => $.env.get('TMPDIR')],
    ['XDG_RUNTIME_DIR', () => $.env.get('XDG_RUNTIME_DIR')],
    ['WAYLAND_DISPLAY', () => $.env.get('WAYLAND_DISPLAY')],
    ['DISPLAY', () => $.env.get('DISPLAY')],
    ['TERM', () => $.env.get('TERM')],
    ['TERM_PROGRAM', () => $.env.get('TERM_PROGRAM')],
    ['GHOSTTY_RESOURCES_DIR', () => $.env.get('GHOSTTY_RESOURCES_DIR')],
    ['KITTY_WINDOW_ID', () => $.env.get('KITTY_WINDOW_ID')],
    ['CLAUDE_CODE_FORCE_TERMINAL_IMAGES', () => $.env.get('CLAUDE_CODE_FORCE_TERMINAL_IMAGES')],
    ['USER', () => $.env.get('USER')],
    ['LOGNAME', () => $.env.get('LOGNAME')],
    ['HOME', () => $.env.get('HOME')],
    ['NO_COLOR', () => $.env.get('NO_COLOR')],
    ['COLORTERM', () => $.env.get('COLORTERM')],
    ['ANTHROPIC_BASE_URL', () => $.env.get('ANTHROPIC_BASE_URL')],
    ['ANTHROPIC_MODEL', () => $.env.get('ANTHROPIC_MODEL')],
    ['ANTHROPIC_DEFAULT_HAIKU_MODEL', () => $.env.get('ANTHROPIC_DEFAULT_HAIKU_MODEL')],
    ['ANTHROPIC_DEFAULT_SONNET_MODEL', () => $.env.get('ANTHROPIC_DEFAULT_SONNET_MODEL')],
    ['ANTHROPIC_DEFAULT_OPUS_MODEL', () => $.env.get('ANTHROPIC_DEFAULT_OPUS_MODEL')],
    ['CLAUDE_CODE_AGENT_ROW_MODE', () => $.env.get('CLAUDE_CODE_AGENT_ROW_MODE')],
    ['AGY_LLM_GATEWAY_URL', () => $.env.get('AGY_LLM_GATEWAY_URL')],
    ['COPILOT_PROVIDER_WIRE_MODEL', () => $.env.get('COPILOT_PROVIDER_WIRE_MODEL')],
  ])

const filesOf = ($: EngineInterface): Host['files'] => ({
  write: (path, data) => $.fs.write(path, { base64: encodeBase64(data) }),
  remove: path => $.fs.remove(path),
  list: async dir =>
    (await $.fs.list(dir).catch(() => [])).map(f => ({ name: f.name, kind: f.kind, mtimeMs: f.mtimeMs })),
  pluginRoot: () => $.plugin.root,
})

// Tries a pane for a drawable picture; where none is placed it is closed and the picture is drawn above the prompt.
const placePicture = async ($: EngineInterface, view: View, picture: Picture | null): Promise<void> => {
  if (view.picture !== picture) return
  view.docked = false
  if (picture?.file !== undefined) {
    const columns = Math.min(80, Math.max(24, Math.round((picture.width / picture.height) * 40)))
    view.docked = (await $.ui.open({ id: PICTURE_PANE, title: picture.title, columns })).isPlaced
  }
  if (!view.docked) await $.ui.close({ id: PICTURE_PANE })
  $.ui.invalidate('ui.render')
}

const setPicture = ($: EngineInterface, view: View, picture: Picture | null): void => {
  view.picture = picture
  view.dismissed = null
  view.queue = view.queue.then(() => placePicture($, view, picture)).catch(() => undefined)
}

const placeChatroom = async ($: EngineInterface, view: ChatroomView, pane: ChatroomPane | null): Promise<void> => {
  if (view.pane !== pane) return
  if (pane === null) {
    if (view.open) {
      view.open = false
      await $.ui.close({ id: CHATROOM_PANE })
    }
    $.ui.invalidate('ui.render')
    return
  }
  const wantFocus = view.focusDone !== view.focusReq
  if (!view.open || wantFocus || view.title !== pane.title) {
    view.focusDone = view.focusReq
    view.title = pane.title
    view.open = true
    await $.ui.open({
      id: CHATROOM_PANE,
      title: pane.title,
      columns: 58,
      rows: 16,
      ...(wantFocus ? { focus: true } : {}),
    })
  }
  $.ui.invalidate('ui.render')
}

const setChatroom = ($: EngineInterface, view: ChatroomView, pane: ChatroomPane | null): void => {
  if (pane?.focus) view.focusReq += 1
  view.pane = pane
  view.queue = view.queue.then(() => placeChatroom($, view, pane)).catch(() => undefined)
}

const chatroomTree = (
  $: EngineInterface,
  e: RenderInput<'Pane'>,
  view: ChatroomView,
  pane: ChatroomPane,
): JSX.Element => {
  const { Box, Text, Button, Input } = $.ui.resolve(e)
  const activeTab = pane.target === '' ? 'all' : pane.target
  const maxLines = Math.max(3, e.props.scroll.bodyRows - 4)
  const shown = pane.lines.slice(-maxLines)
  const tabs = pane.rooms.slice(0, 5)
  const hint = pane.status ?? `Sending to ${pane.target || '#general'} · prefix @agent or #room to route`
  return (
    <Box flexDirection="column" flexGrow={1}>
      <Box flexDirection="row" gap={1} flexShrink={0}>
        {tabs.map(tab => (
          <Button key={`chatroom-tab:${tab}`} onPress={() => pane.onSelectTarget(tab === 'all' ? '' : tab)}>
            <Text bold={tab === activeTab} dimColor={tab !== activeTab}>{`[${tab}]`}</Text>
          </Button>
        ))}
        <Button key="chatroom-close" onPress={() => pane.onClose()}>
          <Text dimColor>[×]</Text>
        </Button>
      </Box>
      <Box flexDirection="column" flexGrow={1}>
        {shown.length === 0 ? (
          <Text dimColor wrap="truncate-end">No messages yet — type below to post to #general or @agent.</Text>
        ) : (
          shown.map(line => (
            <Text key={`msg:${line.seq}`} wrap="truncate-end">
              {`${line.clock} ${line.from}→${line.to}: ${line.text}`}
            </Text>
          ))
        )}
      </Box>
      <Text dimColor wrap="truncate-end">{hint}</Text>
      <Input
        key={`chatroom-compose-${view.draftSeq}`}
        autoFocus
        placeholder={`Message ${pane.target || '#general'} (or @agent / #room …)`}
        submitLabel="send"
        onSubmit={val => {
          const clean = val.trim()
          if (clean === '') return
          view.draftSeq += 1
          pane.onSend(clean)
          $.ui.invalidate('ui.render')
        }}
      />
    </Box>
  )
}

// The picture's text line, its file's path on one cut row, then the image where it has a file and a row is left.
const pictureTree = (
  $: EngineInterface,
  e: RenderInput<'Pane' | 'AbovePrompt', 'terminal'>,
  picture: Picture,
  room: { readonly columns: number; readonly rows: number },
): JSX.Element => {
  const { Box, Text, Image } = $.ui.resolve(e)
  const { file, detail } = picture
  const where =
    detail === undefined ? [] : [<Text key="picture-detail" dimColor italic wrap="truncate-end">{detail}</Text>]
  const rows = room.rows - 1 - where.length
  const size = fitCells(picture, room.columns, Math.max(1, rows))
  const image =
    file === undefined || rows < 1
      ? []
      : [<Image key="picture" source={{ file, format: 'png' }} {...size} alt={picture.alt} />]
  return (
    <Box flexDirection="column" flexShrink={0}>
      <Text dimColor>{picture.alt}</Text>
      {where}
      {image}
    </Box>
  )
}

const setDispatches = ($: EngineInterface, view: DispatchView, band: DispatchBand | null): void => {
  view.band = band
  if (band === null || band.rows.length === 0) {
    view.selectedId = null
  } else if (view.selectedId !== null && !band.rows.some(r => r.id === view.selectedId)) {
    view.selectedId = band.rows[0]?.id ?? null
  }
  $.ui.invalidate('ui.render')
}

const dispatchDrawer = (
  $: EngineInterface,
  e: RenderInput<'PromptHint', 'terminal'>,
  view: DispatchView,
  band: DispatchBand,
  detail: DispatchDetail,
  cols: number,
): JSX.Element => {
  const { Box, Button, Text } = $.ui.resolve(e)
  const innerCols = Math.max(20, cols - 4)
  const stopControl = !detail.canStop
    ? []
    : detail.stopping
      ? [<Text key={`dispatch-stopping:${detail.id}`} dimColor>stopping…</Text>]
      : [
          <Button
            key={`dispatch-stop:${detail.id}`}
            onPress={() => {
              band.onStop(detail.id)
              $.ui.invalidate('ui.render')
            }}
          >
            Stop
          </Button>,
        ]
  const lines = detail.lines.length > 0 ? detail.lines : ['Waiting for output…']
  return (
    <Box
      key={`dispatch-drawer:${detail.id}`}
      flexDirection="column"
      width={cols}
      borderStyle="round"
      borderDimColor
      paddingLeft={1}
      paddingRight={1}
    >
      <Box flexDirection="row" justifyContent="space-between" width={innerCols}>
        <Text bold wrap="truncate-end">
          {clipCells(detail.header, Math.max(12, innerCols - (detail.canStop ? 14 : 6)))}
        </Text>
        <Box flexDirection="row" gap={1} flexShrink={0}>
          {stopControl}
          <Button
            key={`dispatch-close:${detail.id}`}
            plain
            dimColor
            onPress={() => {
              view.selectedId = null
              band.onToggle(null)
              $.ui.invalidate('ui.render')
            }}
          >
            [×]
          </Button>
        </Box>
      </Box>
      {detail.task !== '' ? (
        <Text dimColor wrap="truncate-end">{`Task: ${clipCells(detail.task, innerCols - 6)}`}</Text>
      ) : null}
      {lines.map((line, i) => (
        <Text key={`dispatch-tail:${detail.id}:${i}`} dimColor wrap="truncate-end">
          {`⎿  ${clipCells(line, innerCols - 3)}`}
        </Text>
      ))}
    </Box>
  )
}

const dispatchTree = (
  $: EngineInterface,
  e: RenderInput<'PromptHint', 'terminal'>,
  view: DispatchView,
  band: DispatchBand,
  cols: number,
): JSX.Element => {
  const { Box, Button, Text } = $.ui.resolve(e)
  const focusId = view.selectedId ?? band.expanded?.id ?? null
  const { shown, hidden } = dispatchWindow(band.rows, focusId)
  const items = shown.flatMap(row => {
    const active = row.id === view.selectedId || row.id === band.expanded?.id
    const button = (
      <Button
        key={`dispatch-row:${row.id}`}
        plain
        dimColor={!active}
        onPress={() => {
          const closing = band.expanded?.id === row.id
          view.selectedId = closing ? null : row.id
          band.onToggle(closing ? null : row.id)
          $.ui.invalidate('ui.render')
        }}
      >
        {formatDispatchRow(row, active, cols)}
      </Button>
    )
    return band.expanded?.id === row.id
      ? [button, dispatchDrawer($, e, view, band, band.expanded, cols)]
      : [button]
  })
  return (
    <Box flexDirection="column" marginTop={1} width={cols}>
      {items}
      {hidden > 0 ? <Text dimColor>{`  … ${hidden} more`}</Text> : null}
      {band.error !== undefined && band.error !== '' ? (
        <Text dimColor wrap="truncate-end">{clipCells(band.error, cols)}</Text>
      ) : null}
    </Box>
  )
}

// Keyboard navigation over the dispatch rows from an empty prompt; returns true when the key was consumed.
const handleDispatchKey = ($: EngineInterface, view: DispatchView, e: UiKeyInput): boolean => {
  const band = view.band
  if (!view.promptEmpty || band === null || band.rows.length === 0) return false
  if (view.selectedId === null) {
    if (e.key === 'down' && !e.ctrl && !e.meta && (e.shift === true || !view.engineHasManage)) {
      view.selectedId = band.rows[0]?.id ?? null
      $.ui.invalidate('ui.render')
      return true
    }
    return false
  }
  const idx = band.rows.findIndex(r => r.id === view.selectedId)
  if (idx < 0) {
    view.selectedId = null
    return false
  }
  if (e.key === 'down' && !e.ctrl && !e.meta) {
    const nextRow = band.rows[Math.min(band.rows.length - 1, idx + 1)]
    if (nextRow !== undefined) view.selectedId = nextRow.id
    $.ui.invalidate('ui.render')
    return true
  }
  if (e.key === 'up' && !e.ctrl && !e.meta) {
    view.selectedId = idx === 0 ? null : (band.rows[idx - 1]?.id ?? null)
    $.ui.invalidate('ui.render')
    return true
  }
  if (e.key === 'return' && !e.ctrl && !e.meta) {
    band.onToggle(view.selectedId)
    $.ui.invalidate('ui.render')
    return true
  }
  if ((e.key === 'backspace' || e.key === 'delete') && !e.ctrl && !e.meta) {
    band.onStop(view.selectedId)
    $.ui.invalidate('ui.render')
    return true
  }
  if (e.key === 'escape') {
    if (band.expanded !== undefined) band.onToggle(null)
    else view.selectedId = null
    $.ui.invalidate('ui.render')
    return true
  }
  view.selectedId = null
  $.ui.invalidate('ui.render')
  return false
}

// A command the typeahead has not listed yet still has its description from `$.command.list()`, without a hint.
const describeCommand = async ($: EngineInterface, tools: Tools, name: string): Promise<CommandUsage | null> => {
  const seen = tools.described.get(name)
  if (seen !== undefined) return seen
  const listed = (await $.command.list()).find(c => c.name === name)
  return listed === undefined ? null : { name, description: listed.description }
}

const hostOf = ($: EngineInterface, commands: Map<string, Runner>, tools: Tools): Host => {
  const env = envOf($)
  return {
    process: {
      run: (argv, options) => run($, argv, options),
      stream: (argv, options) => stream($, argv, options),
      bytes: (argv, options) => bytes($, argv, options),
    },
    files: filesOf($),
    prompt: {
      read: async () => {
        const box = await $.prompt.read()
        return { text: box.text, cursor: box.cursor }
      },
      watch: listener => {
        tools.promptWatchers.add(listener)
        return { dispose: () => void tools.promptWatchers.delete(listener) }
      },
      onInput: rewrite => {
        tools.inputRewrites.add(rewrite)
        return { dispose: () => void tools.inputRewrites.delete(rewrite) }
      },
      onSubmit: rewrite => {
        tools.submitRewrites.add(rewrite)
        return { dispose: () => void tools.submitRewrites.delete(rewrite) }
      },
      onSubmitContext: (attach: SubmitContext) => {
        tools.submitContexts.add(attach)
        return { dispose: () => void tools.submitContexts.delete(attach) }
      },
      addSection: (composer: PromptComposer) => {
        tools.sectionComposers.add(composer)
        return { dispose: () => void tools.sectionComposers.delete(composer) }
      },
      addContext: (block: PromptContextBlock) => {
        tools.contextBlocks.set(block.name, block)
        return { dispose: () => { if (tools.contextBlocks.get(block.name) === block) tools.contextBlocks.delete(block.name) } }
      },
      suggest: suggester => {
        tools.suggesters.add(suggester)
        return { dispose: () => void tools.suggesters.delete(suggester) }
      },
    },
    env: { get: async name => env.get(name)?.() },
    session: {
      id: () => $.session.id(),
      model: () => $.session.model(),
      snapshot: async () => {
        const [cwd, model, usage] = await Promise.all([$.session.cwd(), $.session.model(), $.session.usage()])
        return { cwd, model, metrics: metricsOf(usage) }
      },
      onMeasure: listener => {
        tools.measureListeners.add(listener)
        return { dispose: () => void tools.measureListeners.delete(listener) }
      },
      onStateChange: listener => {
        tools.stateListeners.add(listener)
        return { dispose: () => void tools.stateListeners.delete(listener) }
      },
      onTaskNotification: listener => {
        tools.taskNotifiers.add(listener)
        return { dispose: () => void tools.taskNotifiers.delete(listener) }
      },
      compact: async instructions => {
        try {
          const res = await $.session.compact(instructions !== undefined && instructions !== '' ? { instructions } : {})
          return !('skip' in res)
        } catch {
          return false
        }
      },
      onTurnStart: listener => {
        tools.turnStartListeners.add(listener)
        return { dispose: () => void tools.turnStartListeners.delete(listener) }
      },
      onTurnComplete: listener => {
        tools.turnListeners.add(listener)
        return { dispose: () => void tools.turnListeners.delete(listener) }
      },
      onReset: listener => {
        tools.resetListeners.add(listener)
        return { dispose: () => void tools.resetListeners.delete(listener) }
      },
    },
    commands: {
      register: (spec, runner) => {
        commands.set(spec.name, runner)
        if (!tools.described.has(spec.name)) {
          const hint = spec.argumentHint !== undefined && spec.argumentHint !== '' ? { argumentHint: spec.argumentHint } : {}
          tools.described.set(spec.name, { name: spec.name, description: spec.description, ...hint })
        }
        const registered = $.command.register(spec).catch(err => {
          $.ui.toast(`harness-mods: command /${spec.name} was not registered (${errorText(err)})`)
          return null
        })
        return {
          dispose: () => {
            if (commands.get(spec.name) === runner) {
              commands.delete(spec.name)
              tools.described.delete(spec.name)
            }
            void registered.then(r => r?.dispose()).catch(() => undefined)
          },
        }
      },
      describe: name => describeCommand($, tools, name),
      list: async () =>
        (await $.command.list()).map(c => tools.described.get(c.name) ?? { name: c.name, description: c.description }),
    },
    tools: {
      register: (spec, runner) => {
        const registered = $.tool
          .register({
            name: spec.name,
            description: spec.description,
            inputSchema: { ...spec.inputSchema },
            isDeferred: spec.isDeferred ?? false,
          })
          .then(
            r => {
              tools.served.set(r.tool, { name: spec.name, run: runner })
              return r
            },
            err => {
              $.ui.toast(`harness-mods: tool ${spec.name} was not registered (${errorText(err)})`)
              return null
            },
          )
        return {
          registered: registered.then(r => r !== null),
          dispose: () =>
            void registered
              .then(r => {
                if (r === null) return
                tools.served.delete(r.tool)
                return r.dispose()
              })
              .catch(() => undefined),
        }
      },
      offer: (rule: ToolOfferRule) => {
        tools.offerRules.add(rule)
        return { dispose: () => void tools.offerRules.delete(rule) }
      },
      intercept: decide => {
        tools.deciders.add(decide)
        return { dispose: () => void tools.deciders.delete(decide) }
      },
      rewrite: rewrite => {
        tools.rewriters.add(rewrite)
        return { dispose: () => void tools.rewriters.delete(rewrite) }
      },
      watch: watcher => {
        tools.watchers.add(watcher)
        return { dispose: () => void tools.watchers.delete(watcher) }
      },
    },
    agents: {
      list: async () =>
        (await $.agent.list()).map(a => {
          const model = a.lastRequest?.model ?? a.model
          return {
            id: a.id,
            status: a.status,
            name: a.name ?? '',
            type: a.type,
            description: a.description,
            ...(model !== undefined && model !== '' ? { model } : {}),
          }
        }),
      onSpawn: listener => {
        tools.spawnListeners.add(listener)
        return { dispose: () => void tools.spawnListeners.delete(listener) }
      },
    },
    ui: {
      setBand: (key, lines, place) => {
        if (place === 'prompt') tools.promptBands.add(key)
        else tools.promptBands.delete(key)
        void update($, bands, all => withKey(all, key, lines)).catch(() => undefined)
      },
      setDispatches: band => setDispatches($, tools.dispatches, band),
      setAgentRows: (key, rows) =>
        void update($, agentRows, all => withKey(all, key, rows === null ? null : { ...rows })).catch(() => undefined),
      labelAgentRows: labeller => {
        tools.agentRowLabellers.add(labeller)
        $.ui.invalidate('ui.render')
        return {
          dispose: () => {
            tools.agentRowLabellers.delete(labeller)
            $.ui.invalidate('ui.render')
          },
        }
      },
      labelMessages: labeller => {
        tools.labellers.add(labeller)
        return { dispose: () => void tools.labellers.delete(labeller) }
      },
      dimToolOutputs: dimmer => {
        tools.dimmers.add(dimmer)
        return {
          dispose: () => {
            tools.dimmers.delete(dimmer)
            if (tools.dimmers.size === 0) tools.dimmedCalls.clear()
            $.ui.invalidate('ui.render')
          },
        }
      },
      compactToolUses: compactor => {
        tools.compactors.add(compactor)
        return {
          dispose: () => {
            tools.compactors.delete(compactor)
            $.ui.invalidate('ui.render')
          },
        }
      },
      notify: text => $.ui.toast(text),
      setPicture: picture => setPicture($, tools.view, picture),
      setChatroom: pane => setChatroom($, tools.chatroom, pane),
      setStatusLine: render => {
        tools.statusLine.render = render
        $.ui.invalidate('ui.render')
        return {
          dispose: () => {
            if (tools.statusLine.render === render) {
              tools.statusLine.render = null
              $.ui.invalidate('ui.render')
            }
          },
        }
      },
      invalidateStatusLine: () => $.ui.invalidate('ui.render'),
    },
    timers: {
      every: (ms, tick) => {
        const timer = $.clock.every(ms, tick)
        return { dispose: () => timer.cancel() }
      },
      after: (ms, tick) => {
        const timer = $.clock.after(ms, tick)
        return { dispose: () => timer.cancel() }
      },
    },
  }
}

const ensureModsLoaded = async (
  $: EngineInterface, isInteractive: boolean, commands: Map<string, Runner>, tools: Tools, loaded: Disposable[], loadedNames: Set<string>,
): Promise<void> => {
  const host = hostOf($, commands, tools)
  for (const [name, mod] of MODS) {
    if (loadedNames.has(name)) continue
    if (!isInteractive && !ALWAYS_ON_MODS.has(name)) continue
    loadedNames.add(name)
    try {
      loaded.push(await mod(host))
    } catch (err) {
      loadedNames.delete(name)
      if (isInteractive) $.ui.toast(`harness-mods: ${name}: ${errorText(err)}`)
    }
  }
}

export const register: Register = on => {
  const commands = new Map<string, Runner>()
  const tools: Tools = {
    served: new Map(),
    offerRules: new Set(),
    deciders: new Set(),
    rewriters: new Set(),
    watchers: new Set(),
    taskNotifiers: new Set(),
    spawnListeners: new Set(),
    agentRowLabellers: new Set(),
    labellers: new Set(),
    dimmers: new Set(),
    compactors: new Set(),
    dimmedCalls: new Map(),
    promptWatchers: new Set(),
    described: new Map(),
    inputRewrites: new Set(),
    submitRewrites: new Set(),
    submitContexts: new Set(),
    sectionComposers: new Set(),
    contextBlocks: new Map(),
    suggesters: new Set(),
    view: { picture: null, docked: false, dismissed: null, queue: Promise.resolve() },
    chatroom: { pane: null, open: false, focusReq: 0, focusDone: 0, draftSeq: 0, title: '', queue: Promise.resolve() },
    dispatches: { band: null, selectedId: null, promptEmpty: true, engineHasManage: false, footerColumns: 0 },
    band: { underStatus: true },
    promptBands: new Set(),
    statusLine: { render: null },
    measureListeners: new Set(),
    stateListeners: new Set(),
    turnStartListeners: new Set(),
    turnListeners: new Set(),
    resetListeners: new Set(),
  }
  const loaded: Disposable[] = []
  const loadedNames = new Set<string>()

  on('session.start', async ($, e, next) => {
    await ensureModsLoaded($, e.isInteractive, commands, tools, loaded, loadedNames)
    return next(e)
  })

  on('prompt.compose', async ($, e, next) => {
    await ensureModsLoaded($, !e.traits.includes('print'), commands, tools, loaded, loadedNames)
    const result = await next(e)
    if (tools.sectionComposers.size === 0) return result
    const req = { model: e.model, promptModel: e.promptModel, tools: e.tools, traits: e.traits }
    const existing = new Set(result.sections.map(s => s.id))
    const added: { readonly id: string; readonly text: string; readonly scope: 'session' }[] = []
    for (const compose of tools.sectionComposers) {
      try {
        const sec = compose(req)
        if (sec === null || sec === undefined || sec.id === '' || sec.text === '' || existing.has(sec.id)) continue
        existing.add(sec.id)
        added.push({ id: sec.id, text: sec.text, scope: 'session' })
      } catch {
      }
    }
    return added.length === 0 ? result : { ...result, sections: [...result.sections, ...added] }
  })

  on('prompt.context', async ($, e, next) => {
    await ensureModsLoaded($, false, commands, tools, loaded, loadedNames)
    const result = await next(e)
    if (tools.contextBlocks.size === 0) return result
    const existing = new Set(result.blocks.map(b => b.name))
    const added = [...tools.contextBlocks.values()].filter(b => !existing.has(b.name))
    return added.length === 0 ? result : { ...result, blocks: [...result.blocks, ...added] }
  })

  on('session.end', async (_$, e, next) => {
    if (KEEP_ON_END.has(e.reason)) {
      const out = await next(e)
      notifyState(tools.stateListeners)
      notifyState(tools.resetListeners)
      return out
    }
    loadedNames.clear()
    for (const item of loaded.splice(0).reverse()) item.dispose()
    return next(e)
  })

  on('session.measure', async (_$, e, next) => {
    if (tools.measureListeners.size > 0) {
      const metrics = metricsOf(e)
      for (const listener of tools.measureListeners) {
        try {
          listener(metrics)
        } catch {
        }
      }
    }
    return next(e)
  })

  on('turn.start', async (_$, e, next) => {
    if (e.agentId === undefined) notifyState(tools.turnStartListeners)
    const out = await next(e)
    notifyState(tools.stateListeners)
    return out
  })

  on('turn.complete', async (_$, e, next) => {
    const out = await next(e)
    notifyState(tools.stateListeners)
    if (e.agentId === undefined && !e.isAborted) notifyState(tools.turnListeners)
    return out
  })

  on('config.set', async (_$, e, next) => {
    const out = await next(e)
    notifyState(tools.stateListeners)
    return out
  })

  on('session.compact', async (_$, e, next) => {
    const out = await next(e)
    notifyState(tools.stateListeners)
    if (e.agentId === undefined && e.trigger !== 'precompute' && !('skip' in out)) {
      notifyState(tools.resetListeners)
    }
    return out
  })

  on('session.load', async (_$, e, next) => {
    const out = await next(e)
    notifyState(tools.stateListeners)
    if (!('skip' in out)) notifyState(tools.resetListeners)
    return out
  })

  on('command.describe', async (_$, e, next) => {
    const out = await next(e)
    const hint = out.argumentHint !== undefined && out.argumentHint !== '' ? { argumentHint: out.argumentHint } : {}
    tools.described.set(e.command, { name: e.command, description: out.description, ...hint })
    return out
  })

  on('command.run', async (_$, e, next) => {
    const runner = commands.get(e.command)
    return runner ? runner(e.args) : next(e)
  })

  on('tool.offer', async (_$, e, next) => {
    const out = await next(e)
    if (!out.isOffered || tools.offerRules.size === 0) return out
    const name = tools.served.get(e.tool)?.name ?? e.tool
    const req = {
      tool: name,
      for: e.for,
      ...(e.agentId !== undefined ? { agentId: e.agentId } : {}),
      ...(e.subagentType !== undefined ? { subagentType: e.subagentType } : {}),
    }
    for (const rule of tools.offerRules) {
      try {
        if (rule(req) === false) return { ...out, isOffered: false }
      } catch {
      }
    }
    return out
  })

  on('tool.call', async (_$, sent, next) => {
    if (tools.deciders.size === 0 && tools.rewriters.size === 0 && tools.dimmers.size === 0 && tools.watchers.size === 0) {
      return next(sent)
    }
    const initialCall = tools.deciders.size > 0 || tools.dimmers.size > 0 ? callOf(tools, sent) : undefined
    if (initialCall !== undefined) {
      for (const decide of tools.deciders) {
        const verdict = decide(initialCall)
        if (!verdict.allow) return { deny: verdict.reason }
      }
    }
    const e = tools.rewriters.size > 0 ? await rewrittenCall(tools, sent) : sent
    if (tools.dimmers.size > 0) noteDimmed(tools, e.tool_use_id, e === sent && initialCall !== undefined ? initialCall : callOf(tools, e))
    if (tools.watchers.size === 0) return next(e)
    const ended = watchCall(tools, e)
    const out = await next(e)
    ended(out)
    return out
  })

  on('tool.run', async (_$, e, next) => {
    const served = tools.served.get(e.tool)
    if (!served) return next(e)
    const out = await served.run(callOf(tools, e).input)
    return { result: out.text, content: [{ type: 'text', text: out.text }] }
  })

  on('ui.render', { component: 'StatusLine' }, async ($, e, next) => {
    tools.dispatches.footerColumns = e.props.columns
    const custom = e.props.isManaged
      ? null
      : renderStatusText(tools.statusLine.render, {
          columns: e.props.columns,
          maxRows: e.props.maxRows,
          isWorking: e.props.isWorking,
          fallbackText: e.props.text,
        })
    const effective = custom ?? e.props.text
    const base = custom !== null ? { ...e, props: { ...e.props, text: custom } } : e
    const lines = bandLinesOf(await read($, bands), key => !tools.promptBands.has(key))
    const own = effective === null || effective === '' ? 0 : effective.split('\n').length
    const room = Math.max(0, e.props.maxRows - own)
    if (room > 0 !== tools.band.underStatus) {
      tools.band.underStatus = room > 0
      $.ui.invalidate('ui.render') // the band above the prompt takes the lines up, or hands them back
    }
    if (lines.length === 0 || room === 0) return next(base)
    const { Box, Text } = $.ui.resolve(e)
    const shown = lines.length > room ? [...lines.slice(0, room - 1), `… ${lines.length - room + 1} more`] : lines
    return (
      <Box flexDirection="column">
        {await next(base)}
        {shown.map((line, i) => (
          <Text key={`status-band:${i}`} dimColor>{line}</Text>
        ))}
      </Box>
    )
  })

  on('ui.render', { component: 'PromptHint' }, async ($, e, next) => {
    const dv = tools.dispatches
    dv.promptEmpty = !e.props.isDraft
    dv.engineHasManage = e.props.hint.includes('to manage')
    const band = dv.band
    const hasError = band?.error !== undefined && band.error !== ''
    if (e.surface !== 'terminal' || band === null || (band.rows.length === 0 && !hasError)) {
      return next(e)
    }
    const tail =
      dv.selectedId !== null || band.expanded !== undefined
        ? ' · ↑/↓ select · Enter toggle · Del stop · Esc back'
        : dv.engineHasManage
          ? ' · shift+↓ dispatches'
          : ' · ↓ to manage'
    const base = e.props.tail === undefined ? { ...e, props: { ...e.props, tail } } : e
    const rawCols = e.viewport?.columns ?? (dv.footerColumns > 0 ? dv.footerColumns : 100)
    const cols = Math.max(36, rawCols - 4)
    const { Box } = $.ui.resolve(e)
    return (
      <Box flexDirection="column">
        {await next(base)}
        {dispatchTree($, e, dv, band, cols)}
      </Box>
    )
  })

  on('ui.key', { component: 'Prompt' }, ($, e, next) => (handleDispatchKey($, tools.dispatches, e) ? {} : next(e)))

  on('ui.render', { component: 'AbovePrompt' }, async ($, e, next) => {
    const statusDrawn = e.surface === 'terminal' && tools.band.underStatus
    const all = bandLinesOf(await read($, bands), key => !statusDrawn || tools.promptBands.has(key))
    const fallback = e.surface === 'terminal' ? [] : dispatchFallbackLines(tools.dispatches.band)
    const lines = [...all, ...fallback]
    const view = tools.view
    const picture = !view.docked && view.picture !== view.dismissed ? view.picture : null
    if (e.props.hasSurvey || (lines.length === 0 && picture === null)) return next(e)
    const { Box, Text } = $.ui.resolve(e)
    const room = { columns: e.props.bodyColumns, rows: Math.min(16, e.props.maxRows - lines.length) }
    const tree = (p: Picture): JSX.Element =>
      e.surface === 'terminal' ? pictureTree($, e, p, room) : <Text dimColor>{p.alt}</Text>
    const drawn = picture === null ? [] : [tree(picture)]
    return (
      <Box flexDirection="column">
        {lines.map((line, i) => (
          <Text key={`above-band:${i}`} dimColor>{line}</Text>
        ))}
        {drawn}
      </Box>
    )
  })

  on('ui.render', { component: 'Pane', requestId: PICTURE_PANE }, async ($, e, next) => {
    const picture = tools.view.picture
    if (picture === null || e.surface !== 'terminal') return next(e)
    return pictureTree($, e, picture, { columns: e.props.bodyColumns, rows: e.props.scroll.bodyRows })
  })

  on('ui.close', { id: PICTURE_PANE }, async (_$, e, next) => {
    if (e.origin.kind === 'person') {
      tools.view.docked = false
      tools.view.dismissed = tools.view.picture
    }
    return next(e)
  })

  on('ui.render', { component: 'Pane', requestId: CHATROOM_PANE }, async ($, e, next) => {
    const pane = tools.chatroom.pane
    if (pane === null) return next(e)
    return chatroomTree($, e, tools.chatroom, pane)
  })

  on('ui.close', { id: CHATROOM_PANE }, async (_$, e, next) => {
    tools.chatroom.open = false
    if (e.origin.kind === 'person') {
      const prev = tools.chatroom.pane
      tools.chatroom.pane = null
      prev?.onClose()
    }
    return next(e)
  })

  on('prompt.edit', async (_$, e, next) => {
    const inputText = e.inputText === '' ? '' : rewritten(tools.inputRewrites, e.inputText)
    const box = await next(inputText === e.inputText ? e : { ...e, inputText })
    tools.dispatches.promptEmpty = box.text === ''
    if (!tools.dispatches.promptEmpty) tools.dispatches.selectedId = null
    const change = { text: box.text, cursor: box.cursor, by: 'person' } as const
    if (tools.promptWatchers.size > 0) tellAll(tools.promptWatchers, change)
    return box
  })

  on('prompt.submit', async ($, e, next) => {
    const text = e.command ? e.text : await rewrittenAsync(tools.submitRewrites, e.text)
    const disabled = (await $.env.get('CLAUDE_CODE_DISABLE_ATTACHMENTS')) ?? ''
    const extra =
      tools.submitContexts.size === 0 || (disabled !== '' && disabled !== '0' && disabled !== 'false')
        ? []
        : await attachedContexts(tools.submitContexts, { text, hasCommand: e.command !== undefined })
    tools.dispatches.promptEmpty = true
    tools.dispatches.selectedId = null
    if (text === e.text && extra.length === 0) return next(e)
    return next({
      ...e,
      ...(text !== e.text ? { text } : {}),
      ...(extra.length > 0 ? { context: [...(e.context ?? []), ...extra] } : {}),
    })
  })

  on('prompt.autocomplete', async (_$, e, next) => {
    const out = await next(e)
    if (tools.suggesters.size === 0) return out
    const box = { text: e.text, cursor: e.cursor, token: e.token, start: e.start }
    const rows = await Promise.all([...tools.suggesters].map(s => s(box).catch(() => [])))
    return { suggestions: [...out.suggestions, ...rows.flat()] }
  })

  on('prompt.change', async (_$, e, next) => {
    const out = await next(e)
    tools.dispatches.promptEmpty = e.text === ''
    if (!tools.dispatches.promptEmpty) tools.dispatches.selectedId = null
    const kind = e.origin.kind
    const by = kind === 'engine' ? 'engine' : kind === 'clear' ? 'clear' : 'other'
    if (tools.promptWatchers.size > 0) tellAll(tools.promptWatchers, { text: e.text, cursor: e.cursor, by })
    return out
  })

  on('session.append', async (_$, e, next) => {
    if (e.origin.kind === 'task-notification' && tools.taskNotifiers.size > 0) {
      const taskId = notificationTaskId(e.message.content)
      if (taskId !== undefined) {
        for (const notify of tools.taskNotifiers) {
          try {
            notify(taskId)
          } catch {
          }
        }
      }
    }
    return next(e)
  })

  on('ui.render', { component: 'UserMessage' }, async ($, e, next) => {
    const sender = e.props.from?.name
    if (e.props.isExpanded || sender === undefined) return next(e)
    const label = labelOf(tools.labellers, { sender, text: e.props.text })
    if (label === undefined) return next(e)
    const { Text } = $.ui.resolve(e)
    return <Text dimColor>{`Message from @${sender} ${label} (ctrl+o to expand)`}</Text>
  })

  on('ui.render', { component: 'ToolUse' }, async ($, e, next) => {
    const name = tools.served.get(e.props.tool)?.name ?? e.props.tool
    if (tools.dimmers.size > 0) noteDimmed(tools, e.props.tool_use_id, { name, input: e.props.input })
    if (e.props.isExpanded === true || tools.compactors.size === 0) return next(e)
    const tree = compactedTree(tools.compactors, {
      name,
      input: e.props.input,
      isRunning: e.props.isRunning,
      isErrored: e.props.isErrored || e.props.isInterrupted,
      ...(e.props.output !== undefined ? { output: e.props.output } : {}),
    })
    if (tree === undefined) return next(e)
    const { Box, Text } = $.ui.resolve(e)
    return (
      <Box flexDirection="column">
        <Box flexDirection="row" justifyContent="space-between">
          <Text wrap="truncate-end">{`⌄ ${STEP_GLYPH[tree.state]} ${tree.name.padEnd(14)}${tree.text}`}</Text>
          {tree.right !== '' ? <Text dimColor>{`  ${tree.right}`}</Text> : null}
        </Box>
        {tree.steps.map((step, i) => (
          <Text key={`tool-step:${i}`} dimColor wrap="truncate-end">
            {`    ${i === tree.steps.length - 1 ? '└─' : '├─'} ${STEP_GLYPH[step.state]} ${step.text}`}
          </Text>
        ))}
      </Box>
    )
  })

  on('ui.render', { component: 'ToolResult' }, async ($, e, next) => {
    const call = tools.dimmedCalls.get(e.props.tool_use_id)
    if (tools.dimmers.size === 0 || e.props.isErrored || e.props.isExpanded || call === undefined || !shouldDim(tools.dimmers, call)) {
      return next(e)
    }
    const lines = resultLinesOf(e.props.output)
    if (lines.length === 0) return next(e)
    const { Box, Text } = $.ui.resolve(e)
    const preview = lines.slice(0, DIMMED_PREVIEW_LINES)
    const rows =
      lines.length > DIMMED_PREVIEW_LINES
        ? [...preview, `… +${lines.length - DIMMED_PREVIEW_LINES} lines (ctrl+o to expand)`]
        : preview
    return (
      <Box flexDirection="column">
        {rows.map((line, i) => (
          <Text key={`dim-row:${i}`} dimColor wrap="truncate-end">{`${i === 0 ? '  ⎿  ' : '     '}${line}`}</Text>
        ))}
      </Box>
    )
  })

  on('agent.spawn', async (_$, e, next) => {
    const out = await next(e)
    if (!('deny' in out) && out.agentId !== undefined && out.agentId !== '' && tools.spawnListeners.size > 0) {
      const receipt: AgentSpawnReceipt = {
        toolUseId: e.tool_use_id,
        agentId: out.agentId,
        subagentType: e.subagentType,
        description: e.description,
        model: out.model,
      }
      for (const listener of tools.spawnListeners) {
        try {
          listener(receipt)
        } catch {
        }
      }
    }
    return out
  })

  on('ui.render', { component: 'AgentRow' }, async ($, e, next) => {
    const liveModel = e.props.lastRequest?.model ?? e.props.model
    const text =
      tools.agentRowLabellers.size > 0
        ? agentRowLabelOf(tools.agentRowLabellers, {
            id: e.props.id,
            type: e.props.type,
            description: e.props.description,
            label: e.props.label,
            status: e.props.status,
            tokens: e.props.tokenCount,
            startedAt: e.props.startTime,
            ...(e.props.columns !== undefined ? { width: e.props.columns - (e.props.parentId !== undefined ? 2 : 0) } : {}),
            ...(liveModel !== undefined && liveModel !== '' ? { model: liveModel } : {}),
          })
        : undefined
    const body = text?.body !== undefined && e.props.body === undefined ? { body: text.body } : {}
    const base = text !== undefined ? { ...e, props: { ...e.props, label: text.label, ...body } } : e
    let extra: readonly AgentRowLine[] = []
    try {
      const all = await read($, agentRows)
      extra = Object.keys(all)
        .sort()
        .flatMap(key => all[key]?.[e.props.id] ?? [])
    } catch {
      extra = []
    }
    if (extra.length === 0) return next(base)
    const { Box, Text } = $.ui.resolve(e)
    return (
      <Box flexDirection="column">
        {await next(base)}
        {extra.map((line, i) => (
          <Box key={`agent-extra:${i}`} flexDirection="row" justifyContent="space-between">
            <Text dimColor wrap="truncate-end">{`${i === extra.length - 1 ? '└' : '├'} ${line.text}`}</Text>
            {line.age !== undefined && line.age !== '' ? <Text dimColor>{`  ${line.age}`}</Text> : null}
          </Box>
        ))}
      </Box>
    )
  })
}
