// Sends opencode's prompt, tool and turn-end events to the harness hook binary; failed hooks have no effect.
import { spawn } from "node:child_process"

const HOOK = "__HOOK_BINARY__"
const DISPATCH_RE = /\b(20\d{6}T\d{6}\.\d{3}-[a-z0-9_-]+)\b/i

function matchDispatchID(title) {
  const m = typeof title === "string" ? DISPATCH_RE.exec(title) : null
  return m ? m[1] : ""
}

// run sends one event to the hook binary with the payload as JSON on stdin and resolves with its reply document.
function run(event, payload, timeoutMs, extraEnv) {
  return new Promise((resolve) => {
    const done = (reply) => resolve(reply && typeof reply === "object" ? reply : {})
    try {
      let out = ""
      const child = spawn(HOOK, [event], {
        env: { ...process.env, ...(extraEnv || {}), CLAUDE_CODE_HOOK_AGENT: "opencode" },
        stdio: ["pipe", "pipe", "ignore"],
        timeout: timeoutMs,
      })
      child.stdout.on("data", (chunk) => (out += chunk))
      child.on("error", () => done({}))
      child.on("close", () => {
        try {
          done(JSON.parse(out || "{}"))
        } catch {
          done({})
        }
      })
      child.stdin.on("error", () => {})
      child.stdin.end(JSON.stringify({ hook_event_name: event, ...payload }))
    } catch {
      done({})
    }
  })
}

// detach starts the hook binary in its own process group so a turn-end Stop hook outlives `opencode run`.
function detach(event, payload, extraEnv) {
  try {
    const child = spawn(HOOK, [event], {
      env: { ...process.env, ...(extraEnv || {}), CLAUDE_CODE_HOOK_AGENT: "opencode" },
      stdio: ["pipe", "ignore", "ignore"],
      detached: true,
    })
    child.on("error", () => {})
    child.stdin.on("error", () => {})
    child.stdin.end(JSON.stringify({ hook_event_name: event, ...payload }))
    child.unref()
  } catch {
  }
}

// extractContext pulls hook-supplied additionalContext or systemMessage out of a hook reply document.
function extractContext(reply) {
  const parts = []
  if (typeof reply?.systemMessage === "string" && reply.systemMessage.trim()) {
    parts.push(reply.systemMessage.trim())
  }
  const add = reply?.hookSpecificOutput?.additionalContext
  if (typeof add === "string" && add.trim()) {
    parts.push(add.trim())
  }
  return parts.join("\n\n")
}

// extractResources pulls one or more resource labels from a tool input for OpenCode v2 permission requests.
function extractResources(input) {
  if (input && typeof input === "object") {
    for (const key of ["filePath", "file_path", "path", "Path", "command", "cmd", "url"]) {
      if (typeof input[key] === "string" && input[key].trim()) return [input[key].trim()]
    }
  }
  return ["*"]
}

export default {
  id: "claude-code-harness",
  async setup(ctx) {
    const cwd = ctx.location?.directory ?? process.cwd()
    const base = (sessionID) => ({ session_id: sessionID ?? "", cwd })
    const started = new Set()
    const sessionContext = new Map()
    const promptContext = new Map()
    const toolContext = new Map()
    const MAX_TOOL_CONTEXT_CHARS = 8192
    const pushToolContext = (sessionID, text) => {
      const clean = typeof text === "string" ? text.trim() : ""
      if (!sessionID || !clean) return
      const list = toolContext.get(sessionID) ?? []
      if (list.includes(clean)) return
      let total = list.reduce((n, s) => n + s.length + 2, 0)
      if (total + clean.length > MAX_TOOL_CONTEXT_CHARS) {
        const room = MAX_TOOL_CONTEXT_CHARS - total
        if (room < 64) return
        list.push(clean.slice(0, room))
      } else {
        list.push(clean)
      }
      toolContext.set(sessionID, list)
    }
    const children = new Map()
    const sessionDispatches = new Map()
    const dispatchEnvFor = (sessionID) => {
      const id = process.env.CLAUDE_CODE_DISPATCH_ID || sessionDispatches.get(sessionID ?? "") || ""
      return id ? { CLAUDE_CODE_DISPATCH_ID: id } : undefined
    }

    const registrations = [
      await ctx.session.hook("prompt", async (event) => {
        const key = event.sessionID ?? ""
        toolContext.delete(key)
        const first = !started.has(key)
        const lookup = !process.env.CLAUDE_CODE_DISPATCH_ID && !sessionDispatches.has(key)
        if (first || lookup) {
          started.add(key)
          const info = await Promise.resolve(ctx.session.get({ sessionID: key })).catch(() => null)
          const did = process.env.CLAUDE_CODE_DISPATCH_ID || matchDispatchID(info?.title)
          if (did) sessionDispatches.set(key, did)
          if (first && info?.parentID && !children.has(key)) {
            children.set(key, { parent: info.parentID, agent: { agent_id: key, agent_type: String(info.agent ?? "") } })
          }
        }
        const extraEnv = dispatchEnvFor(key)
        const child = children.get(key)
        if (first && child) {
          const startReply = await run("SubagentStart", { ...base(child.parent), ...child.agent }, 10_000, extraEnv)
          sessionContext.set(key, extractContext(startReply))
          return
        }
        if (child) return
        if (first) {
          const [startReply, promptReply] = await Promise.all([
            run("SessionStart", { ...base(key), source: "startup" }, 10_000, extraEnv),
            run("UserPromptSubmit", { ...base(key), prompt: event.prompt?.text ?? "" }, 10_000, extraEnv),
          ])
          sessionContext.set(key, extractContext(startReply))
          promptContext.set(key, extractContext(promptReply))
          return
        }
        const promptReply = await run("UserPromptSubmit", { ...base(key), prompt: event.prompt?.text ?? "" }, 10_000, extraEnv)
        promptContext.set(key, extractContext(promptReply))
      }),
      await ctx.session.hook("context", async (event) => {
        try {
          const key = event?.sessionID ?? ""
          if (!Array.isArray(event.system)) return
          const toolText = toolContext.get(key)?.join("\n\n") ?? ""
          for (const text of [sessionContext.get(key), promptContext.get(key), toolText]) {
            if (text) event.system.push({ type: "text", text })
          }
        } catch {
        }
      }),
      await ctx.session.hook("compaction", async (event) => {
        await run("PreCompact", { ...base(event?.sessionID), trigger: "auto" }, 10_000)
      }),
      await ctx.tool.hook("execute.before", async (event) => {
        const extraEnv = dispatchEnvFor(event.sessionID)
        const payload = {
          ...base(event.sessionID),
          ...(extraEnv ? { permission_mode: "bypassPermissions" } : {}),
          tool_name: event.tool,
          tool_use_id: event.id,
          tool_input: event.input,
        }
        const reply = await run("PreToolUse", payload, 10_000, extraEnv)
        const verdict = reply.hookSpecificOutput?.permissionDecision
        const reason = reply.hookSpecificOutput?.permissionDecisionReason || "denied by settings.json"
        if (verdict === "deny") throw new Error(reason)
        if (verdict === "ask" || verdict === "force_ask") {
          const createPerm = ctx.client?.session?.permission?.create
          if (typeof createPerm === "function" && event.sessionID) {
            const res = await createPerm({
              sessionID: event.sessionID,
              action: String(event.tool ?? "tool"),
              resources: extractResources(event.input),
              metadata: { reason, gate: verdict },
            }).catch(() => null)
            const effect = res?.data?.effect ?? res?.effect
            if (effect === "deny" || !effect) throw new Error(reason)
          } else {
            throw new Error(reason)
          }
        }
        const next = reply.hookSpecificOutput?.updatedInput
        if (next && typeof next === "object") event.input = next
        const ctxText = extractContext(reply)
        if (ctxText) pushToolContext(event.sessionID ?? "", ctxText)
      }),
      await ctx.tool.hook("execute.after", async (event) => {
        const failed = event.status === "error"
        const payload = { ...base(event.sessionID), tool_name: event.tool, tool_use_id: event.id, tool_input: event.input }
        if (failed) payload.error = String(event.error?.message ?? "")
        else payload.tool_response = event.result
        const reply = await run(failed ? "PostToolUseFailure" : "PostToolUse", payload, 15_000, dispatchEnvFor(event.sessionID))
        const ctxText = extractContext(reply)
        if (ctxText) pushToolContext(event.sessionID ?? "", ctxText)
        if (!failed) {
          const updated = reply.hookSpecificOutput?.updatedToolOutput
          if (updated !== undefined && updated !== null) {
            if (typeof updated === "object" && !Array.isArray(updated)) {
              event.result = updated
            } else if (typeof updated === "string") {
              event.result = event.result && typeof event.result === "object" ? { ...event.result, output: updated } : updated
            }
          }
        }
      }),
    ]

    const controller = new AbortController()
    void (async () => {
      try {
        const types = ["session.created", "session.execution.succeeded", "session.execution.failed"]
        for await (const event of ctx.event.subscribe({ types, signal: controller.signal })) {
          const id = event.data?.sessionID
          if (event.type === "session.created") {
            if (event.data?.parentID && !children.has(id)) {
              const agent = { agent_id: id, agent_type: String(event.data.agent ?? "") }
              children.set(id, { parent: event.data.parentID, agent })
            }
            continue
          }
          if (!started.has(id)) continue
          const child = children.get(id)
          const extraEnv = dispatchEnvFor(id)
          if (child) detach("SubagentStop", { ...base(child.parent), ...child.agent }, extraEnv)
          else detach("Stop", base(id), extraEnv)
          toolContext.delete(id)
          sessionDispatches.delete(id)
        }
      } catch {
      }
    })()

    return async () => {
      controller.abort()
      for (const registration of registrations) await registration?.dispose?.()
    }
  },
}
