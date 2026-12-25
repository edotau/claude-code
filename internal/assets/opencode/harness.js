// Sends opencode's prompt, tool and turn-end events to the harness IPC socket (or hook binary fallback).
import { spawn } from "node:child_process"
import net from "node:net"
import path from "node:path"

const HOOK = "__HOOK_BINARY__"
const IPC_SOCK = path.join(path.dirname(path.dirname(HOOK)), "state", "ipc.sock")
const DISPATCH_RE = /\b(20\d{6}T\d{6}\.\d{3}-[a-z0-9_-]+)\b/i

let ipcSock = null
let ipcConnecting = null
let ipcBuf = ""
let ipcNextID = 1
const ipcPending = new Map()

function dropIPC() {
  const s = ipcSock
  ipcSock = null
  ipcConnecting = null
  ipcBuf = ""
  if (s) {
    try { s.destroy() } catch {}
  }
  for (const [id, entry] of ipcPending) {
    clearTimeout(entry.timer)
    ipcPending.delete(id)
    entry.reject(new Error("ipc closed"))
  }
}

function connectIPC() {
  if (ipcSock && !ipcSock.destroyed) return Promise.resolve(ipcSock)
  if (ipcConnecting) return ipcConnecting
  ipcConnecting = new Promise((resolve, reject) => {
    const s = net.createConnection(IPC_SOCK)
    let opened = false
    s.setEncoding("utf8")
    const onErr = (err) => {
      if (!opened) {
        ipcConnecting = null
        reject(err)
      } else {
        dropIPC()
      }
    }
    s.on("connect", () => {
      opened = true
      ipcSock = s
      ipcConnecting = null
      if (ipcPending.size === 0 && typeof s.unref === "function") s.unref()
      resolve(s)
    })
    s.on("data", (chunk) => {
      ipcBuf += chunk
      const lines = ipcBuf.split("\n")
      ipcBuf = lines.pop() ?? ""
      for (const line of lines) {
        if (!line.trim()) continue
        let msg
        try { msg = JSON.parse(line) } catch { continue }
        const entry = ipcPending.get(msg.id)
        if (!entry) continue
        clearTimeout(entry.timer)
        ipcPending.delete(msg.id)
        if (ipcPending.size === 0 && ipcSock && typeof ipcSock.unref === "function") ipcSock.unref()
        if (msg.ok) entry.resolve(msg.result && typeof msg.result === "object" ? msg.result : {})
        else entry.reject(new Error(msg.error || "ipc failed"))
      }
    })
    s.on("error", onErr)
    s.on("close", () => {
      if (opened) dropIPC()
    })
  })
  return ipcConnecting
}

function canUseIPC(event, extraEnv) {
  if (event === "SessionStart") return false
  if (process.env.CLAUDE_CODE_HOOK_NO_IPC || process.env.CODEMODE || process.env.CLAUDE_CODE_SCAN_GATE) return false
  if (extraEnv && Object.keys(extraEnv).length > 0 && event === "UserPromptSubmit") return false
  return true
}

function callIPCHook(event, payload, timeoutMs) {
  return connectIPC().then((s) => new Promise((resolve, reject) => {
    const id = ipcNextID++
    if (typeof s.ref === "function") s.ref()
    const timer = setTimeout(() => {
      ipcPending.delete(id)
      if (ipcPending.size === 0 && typeof s.unref === "function") s.unref()
      reject(new Error("ipc timeout"))
    }, timeoutMs || 10_000)
    ipcPending.set(id, { resolve, reject, timer })
    const frame = JSON.stringify({
      schema: 1,
      id,
      op: "hook",
      args: {
        agent: "opencode",
        event,
        payload: { hook_event_name: event, ...payload },
        timeout_ms: timeoutMs || 10_000,
        owner_pid: process.pid,
      },
    })
    try {
      s.write(frame + "\n")
    } catch (err) {
      clearTimeout(timer)
      ipcPending.delete(id)
      reject(err)
    }
  }))
}

function matchDispatchID(title) {
  const m = typeof title === "string" ? DISPATCH_RE.exec(title) : null
  return m ? m[1] : ""
}

// run sends one event over the warm daemon IPC socket, falling back to spawning the hook binary.
function run(event, payload, timeoutMs, extraEnv) {
  if (canUseIPC(event, extraEnv)) {
    return callIPCHook(event, payload, timeoutMs).catch(() => runSpawn(event, payload, timeoutMs, extraEnv))
  }
  return runSpawn(event, payload, timeoutMs, extraEnv)
}

function runSpawn(event, payload, timeoutMs, extraEnv) {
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

// detach sends turn-end Stop to the warm daemon socket when live, else spawns in its own process group.
function detach(event, payload, extraEnv) {
  if (canUseIPC(event, extraEnv) && ipcSock && !ipcSock.destroyed) {
    callIPCHook(event, payload, 5_000).catch(() => detachSpawn(event, payload, extraEnv))
    return
  }
  detachSpawn(event, payload, extraEnv)
}

function detachSpawn(event, payload, extraEnv) {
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

    const held = new Map()
    const running = new Map()
    const lastReply = async (sessionID) => {
      const messages = await Promise.resolve(ctx.session.context({ sessionID })).catch(() => [])
      const reply = Array.isArray(messages) ? messages.findLast((m) => m?.type === "assistant") : undefined
      return (reply?.content ?? []).filter((p) => p?.type === "text").map((p) => p.text).join("\n")
    }
    const prompts = new Map()
    const stop = async (sessionID) => {
      const turn = prompts.get(sessionID)
      const reply = await run("Stop", {
        ...base(sessionID),
        last_assistant_message: await lastReply(sessionID),
        stop_hook_active: held.has(sessionID),
        fullyIdle: ![...running.values()].includes(sessionID),
      }, 15_000)
      if (reply?.decision !== "block" || !reply.reason || prompts.get(sessionID) !== turn) return
      held.set(sessionID, reply.reason)
      await ctx.session.prompt({ sessionID, text: reply.reason })
    }

    const registrations = [
      await ctx.session.hook("prompt", async (event) => {
        const key = event.sessionID ?? ""
        prompts.set(key, (prompts.get(key) ?? 0) + 1)
        if (held.has(key) && held.get(key) === event.prompt?.text) return
        held.delete(key)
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
        const ended = "session.execution."
        const types = ["session.created", `${ended}succeeded`, `${ended}failed`, `${ended}interrupted`]
        for await (const event of ctx.event.subscribe({ types, signal: controller.signal })) {
          const id = event.data?.sessionID
          if (event.type === "session.created") {
            if (event.data?.parentID && !children.has(id)) {
              const agent = { agent_id: id, agent_type: String(event.data.agent ?? "") }
              children.set(id, { parent: event.data.parentID, agent })
            }
            if (event.data?.parentID) running.set(id, event.data.parentID)
            continue
          }
          running.delete(id)
          if (!started.has(id)) continue
          const child = children.get(id)
          const extraEnv = dispatchEnvFor(id)
          if (child) detach("SubagentStop", { ...base(child.parent), ...child.agent }, extraEnv)
          else if (extraEnv || event.type !== `${ended}succeeded`) detach("Stop", base(id), extraEnv)
          else stop(id).catch(() => {})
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
