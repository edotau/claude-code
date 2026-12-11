package pi

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// handbackTool is the tool name the model calls with the stage's final result.
const handbackTool = "handback"

// handbackDef is the Pi tool definition; parameters is the stage's output JSON Schema, which Pi validates as is.
type handbackDef struct {
	Name             string          `json:"name"`
	Label            string          `json:"label"`
	Description      string          `json:"description"`
	PromptSnippet    string          `json:"promptSnippet"`
	PromptGuidelines []string        `json:"promptGuidelines"`
	Parameters       json.RawMessage `json:"parameters"`
}

// handbackExtTmpl registers the tool when def is set; terminate skips the follow-up LLM call, details carry the
// validated arguments. Later verbs wire hook and Signal+Stop pacing listeners.
const handbackExtTmpl = `const def = %s;
export default function (pi) {
  let turn = { maxTurns: %d, deadlineMs: %d, startedAt: Date.now(), turnIndex: 0 };
  if (def) pi.registerTool({ ...def, async execute(_id, params) {
    return { content: [{ type: "text", text: "Hand-back recorded." }], details: params, terminate: true };
  } });
  pi.on("before_agent_start", () => { turn.startedAt = Date.now(); turn.turnIndex = 0; });
%s%s}
`

// hookImport is the one import the hook listeners need; an ES module takes it only at the top of the file.
const hookImport = `import { spawn } from "node:child_process";
`

// hookListenersJS sends a leaf's tool calls to the hook binary (__HOOK__): a deny or ask verdict blocks the call,
// updatedInput rewrites it, a masked result replaces the output. A hook that fails or times out has no effect.
const hookListenersJS = `  const HOOK = __HOOK__;
  const runHook = (event, payload, timeoutMs) => new Promise((resolve) => {
    const done = (r) => resolve(r && typeof r === "object" ? r : {});
    try {
      let out = "";
      const child = spawn(HOOK, [event], { env: { ...process.env, HARNESS_HOOK_AGENT: "pi" }, stdio: ["pipe", "pipe", "ignore"], timeout: timeoutMs });
      child.stdout.on("data", (c) => (out += c));
      child.on("error", () => done({}));
      child.on("close", () => { try { done(JSON.parse(out || "{}")); } catch { done({}); } });
      child.stdin.on("error", () => {});
      const base = { hook_event_name: event, session_id: process.env.CLAUDE_CODE_DISPATCH_ID || "", cwd: process.cwd() };
      child.stdin.end(JSON.stringify({ ...base, ...payload }));
    } catch { done({}); }
  });
  pi.on("tool_call", async (event) => {
    if (event.toolName === "handback") return;
    const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input };
    const out = (await runHook("PreToolUse", call, 10000)).hookSpecificOutput || {};
    if (out.permissionDecision === "deny" || out.permissionDecision === "ask") {
      return { block: true, reason: out.permissionDecisionReason || "denied by settings.json" };
    }
    if (out.updatedInput && typeof out.updatedInput === "object") {
      for (const k of Object.keys(event.input)) delete event.input[k];
      Object.assign(event.input, out.updatedInput);
    }
  });
  pi.on("tool_result", async (event) => {
    if (event.toolName === "handback") return;
    const text = (event.content || []).filter((c) => c && c.type === "text").map((c) => c.text).join("\n");
    const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input };
    const reply = event.isError
      ? await runHook("PostToolUseFailure", { ...call, error: text }, 15000)
      : await runHook("PostToolUse", { ...call, tool_response: text }, 15000);
    const masked = reply.hookSpecificOutput && reply.hookSpecificOutput.updatedToolOutput;
    if (typeof masked === "string") return { content: [{ type: "text", text: masked }] };
  });
`

// pacingListenersJS adds append-only Signal+Stop pacing on tool_result and turn/deadline stops on tool_call.
const pacingListenersJS = `  pi.on("turn_start", (event) => {
    if (typeof event.turnIndex === "number") turn.turnIndex = event.turnIndex;
  });
  pi.on("tool_call", (event) => {
    if (event.toolName === "handback") return;
    if (turn.maxTurns > 0 && (turn.turnIndex || 0) >= turn.maxTurns) {
      return { block: true, reason: "Turn budget (" + turn.maxTurns + ") reached; do not call more tools—synthesize and return your final answer now." };
    }
    if (turn.deadlineMs > 0 && turn.startedAt > 0 && Date.now() - turn.startedAt >= turn.deadlineMs * 0.9) {
      return { block: true, reason: "Wall-clock budget nearly exhausted; do not call more tools—synthesize and return your final answer now." };
    }
  });
  pi.on("tool_result", (event) => {
    if (event.toolName === "handback") return;
    const notes = [];
    const used = (turn.turnIndex || 0) + 1;
    if (turn.maxTurns > 0 && used >= turn.maxTurns) {
      notes.push("tool turn " + used + "/" + turn.maxTurns + " complete — final turn next; synthesize and return your final answer without further tool calls");
    }
    if (turn.deadlineMs > 0 && turn.startedAt > 0) {
      const elapsed = Date.now() - turn.startedAt;
      if (elapsed >= turn.deadlineMs * 0.8) {
        notes.push((elapsed / 1000).toFixed(1) + "s/" + (turn.deadlineMs / 1000).toFixed(1) + "s elapsed (>=80% of deadline) — return your final answer now");
      } else if (elapsed >= turn.deadlineMs * 0.5) {
        notes.push((elapsed / 1000).toFixed(1) + "s/" + (turn.deadlineMs / 1000).toFixed(1) + "s elapsed — pace remaining lookups to finish before deadline");
      }
    }
    if (notes.length === 0) return;
    const suffix = "\n[pacing: " + notes.join("; ") + "]";
    const blocks = Array.isArray(event.content) ? [...event.content] : [];
    const last = blocks.length - 1;
    if (last >= 0 && blocks[last] && blocks[last].type === "text") {
      blocks[last] = { ...blocks[last], text: (blocks[last].text || "") + suffix };
    } else {
      blocks.push({ type: "text", text: suffix.trimStart() });
    }
    return { content: blocks };
  });
`

// hookListeners is the listener source for hookBin; "" when no hook binary is wired.
func hookListeners(hookBin string) string {
	if hookBin == "" {
		return ""
	}
	return strings.Replace(hookListenersJS, "__HOOK__", strconv.Quote(hookBin), 1)
}

// poolExtSource is the warm worker's extension: hand-back, turn-setup, optional hook listeners, and Signal+Stop pacing.
func poolExtSource(hookBin string) string {
	listeners := hookListeners(hookBin)
	body := strings.TrimSuffix(poolHandbackExt, "}\n") + listeners + pacingListenersJS + "}\n"
	if listeners == "" {
		return body
	}
	return hookImport + body
}

// newHandbackDef is the handback tool definition as JSON, with schema as its parameters.
func newHandbackDef(schema []byte) ([]byte, error) {
	if !json.Valid(schema) {
		return nil, fmt.Errorf("pi: output schema is not JSON")
	}
	return json.Marshal(handbackDef{Name: handbackTool, Label: "Handback",
		Description:      "Return the final result of this task as typed arguments.",
		PromptSnippet:    "Hand back the final result as typed arguments",
		PromptGuidelines: []string{"Call handback exactly once, as your last action, with the final result as its arguments."},
		Parameters:       schema})
}

// poolHandbackCmd is the worker extension command that registers handback for the current turn.
const poolHandbackCmd = "handback-schema"

// poolHandbackFile is the worker extension's name inside the pool's agent directory.
const poolHandbackFile = "handback.js"

// poolSetupCmd is the worker extension command that sets the current turn's system text and trace headers.
const poolSetupCmd = "turn-setup"

// poolHandbackExt is loaded by every warm worker; a new session restores base tools and drops turn state so none leaks.
const poolHandbackExt = `export default function (pi) {
  let turn = {};
  let baseTools = null;
  const ensureBase = () => {
    if (!baseTools) baseTools = pi.getActiveTools().filter((t) => t !== "handback" && t !== "codemode");
  };
  const drop = () => {
    ensureBase();
    for (const name of Object.keys(turn.env || {})) delete process.env[name];
    delete process.env.CODEMODE;
    pi.setActiveTools([...baseTools]);
  };
  const registerHandback = (def) => {
    pi.registerTool({ ...def, async execute(_id, params) {
      return { content: [{ type: "text", text: "Hand-back recorded." }], details: params, terminate: true };
    } });
    pi.setActiveTools([...new Set([...pi.getActiveTools(), "handback"])]);
  };
  pi.on("session_start", () => { drop(); turn = {}; });
  pi.on("before_agent_start", (event) => {
    turn.startedAt = Date.now();
    turn.turnIndex = 0;
    return turn.system ? { systemPrompt: event.systemPrompt + "\n\n" + turn.system } : undefined;
  });
  pi.on("before_provider_headers", (event) => { Object.assign(event.headers, turn.headers || {}); });
  pi.registerCommand("` + poolSetupCmd + `", { description: "Set this turn's system text, trace headers, codemode, tools, pacing, and optional handback schema", handler: async (args) => {
    ensureBase();
    const cfg = JSON.parse(args);
    turn = {
      system: cfg.system, headers: cfg.headers, env: cfg.env || {},
      maxTurns: cfg.max_turns || 0, deadlineMs: cfg.deadline_ms || 0, startedAt: Date.now(), turnIndex: 0,
    };
    Object.assign(process.env, turn.env);
    let active = [...baseTools];
    if (Array.isArray(cfg.allowed_tools)) {
      active = active.filter((t) => cfg.allowed_tools.includes(t));
    }
    if (cfg.disallow_write) {
      active = active.filter((t) => t !== "write" && t !== "edit");
    }
    if (cfg.codemode === "on") {
      process.env.CODEMODE = "on";
      if (!active.includes("codemode")) active.push("codemode");
    }
    pi.setActiveTools(active);
    if (cfg.handback) registerHandback(cfg.handback);
  } });
  pi.registerCommand("` + poolHandbackCmd + `", { description: "Register handback for this turn", handler: async (args) => {
    registerHandback(JSON.parse(args));
  } });
}
`

// poolSetupPrompt builds one /turn-setup RPC prompt carrying system text, trace headers, codemode, tools, and pacing.
func poolSetupPrompt(req PoolRequest) (string, error) {
	setup := struct {
		System        string            `json:"system,omitempty"`
		Headers       map[string]string `json:"headers,omitempty"`
		Env           map[string]string `json:"env,omitempty"` // set in the worker for this turn, so a child dispatch names its parent
		CodeMode      string            `json:"codemode,omitempty"`
		AllowedTools  *[]string         `json:"allowed_tools,omitempty"`
		DisallowWrite bool              `json:"disallow_write,omitempty"`
		MaxTurns      int               `json:"max_turns,omitempty"`
		DeadlineMS    int64             `json:"deadline_ms,omitempty"`
		Handback      json.RawMessage   `json:"handback,omitempty"`
	}{
		System:        req.System,
		CodeMode:      req.CodeMode,
		AllowedTools:  piAllowedToolsPtr(req.AllowedTools),
		DisallowWrite: req.ReadOnly || disallowsWriteTools(req.DisallowedTools),
		MaxTurns:      max(0, req.MaxTurns),
		DeadlineMS:    max(int64(0), req.DeadlineMS),
	}
	if req.Dispatch != "" || req.AgentType != "" || req.TargetProfile != "" {
		setup.Headers = map[string]string{}
		if req.Dispatch != "" {
			setup.Headers[servers.HeaderDispatch] = req.Dispatch
			setup.Headers[servers.HeaderTry] = strconv.Itoa(req.Try)
			setup.Env = map[string]string{
				subagents.DispatchIDEnv: req.Dispatch, subagents.DispatchDepthEnv: strconv.Itoa(req.Depth),
			}
		}
		if req.AgentType != "" {
			setup.Headers[servers.HeaderAgentType] = req.AgentType
		}
		if req.TargetProfile != "" {
			setup.Headers[servers.HeaderTargetProfile] = req.TargetProfile
		}
	}
	if len(req.Schema) > 0 {
		def, err := newHandbackDef(req.Schema)
		if err != nil {
			return "", err
		}
		setup.Handback = def
	}
	enc, err := json.Marshal(setup)
	return "/" + poolSetupCmd + " " + string(enc), err
}

// piAllowedToolsPtr distinguishes an unset allowlist (nil) from a non-empty allowlist with zero Pi matches (&[]{}).
func piAllowedToolsPtr(allowed []string) *[]string {
	list, ok := piAllowedTools(allowed)
	if !ok {
		return nil
	}
	return &list
}

// piAllowedTools maps roster tool names to Pi's builtin tool names; ok reports at least one non-empty entry.
func piAllowedTools(allowed []string) ([]string, bool) {
	out := []string{}
	hasEntry := false
	add := func(names ...string) {
		for _, n := range names {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	for _, raw := range allowed {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if tok == "" {
			continue
		}
		hasEntry = true
		switch tok {
		case "read":
			add("read")
		case "bash":
			add("bash")
		case "grep":
			add("grep")
		case "glob", "find":
			add("find", "ls")
		case "ls":
			add("ls")
		case "edit", "multiedit", "notebookedit":
			add("edit")
		case "write":
			add("write")
		case "codemode":
			add("codemode")
		}
	}
	if !hasEntry {
		return nil, false
	}
	return out, true
}

// writeHandbackExt writes the per-run extension: handback schema, hook listeners, and Signal+Stop pacing when active.
func writeHandbackExt(dir string, spec subagents.LaunchSpec, hookBin string) (string, error) {
	def := []byte("null")
	if len(spec.OutputSchema) > 0 {
		var err error
		if def, err = newHandbackDef(spec.OutputSchema); err != nil {
			return "", err
		}
	}
	maxTurns := max(0, max(spec.MaxTurns, spec.Budget.MaxTurns))
	deadlineMS := max(int64(0), spec.Budget.Deadline.Milliseconds())
	listeners := hookListeners(hookBin)
	pacing := ""
	if spec.Tools && (maxTurns > 0 || deadlineMS > 0) {
		pacing = pacingListenersJS
	}
	if len(spec.OutputSchema) == 0 && listeners == "" && pacing == "" {
		return "", nil
	}
	src := fmt.Sprintf(handbackExtTmpl, def, maxTurns, deadlineMS, listeners, pacing)
	if listeners != "" {
		src = hookImport + src
	}
	path := filepath.Join(dir, "handback.js")
	if err := fsx.WriteAtomic(path, []byte(src), 0o600); err != nil {
		return "", fmt.Errorf("pi: write handback extension: %w", err)
	}
	return path, nil
}
