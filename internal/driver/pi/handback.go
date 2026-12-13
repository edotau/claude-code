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

// handbackExtTmpl registers handback when def is set plus optional extra tools, hook, and pacing listeners.
const handbackExtTmpl = `const def = %s;
export default function (pi) {
  let turn = { maxTurns: %d, deadlineMs: %d, startedAt: Date.now(), turnIndex: 0 };
  const extraTools = [];
  if (def) {
    pi.registerTool({ ...def, async execute(_id, params) {
      return { content: [{ type: "text", text: "Hand-back recorded." }], details: params, terminate: true };
    } });
    extraTools.push(def.name);
  }
  pi.on("before_agent_start", () => {
    turn.startedAt = Date.now();
    turn.turnIndex = 0;
    if (extraTools.length > 0) pi.setActiveTools([...new Set([...pi.getActiveTools(), ...extraTools])]);
  });
%s%s%s}
`

// hookImport is the one import the hook listeners need; an ES module takes it only at the top of the file.
const hookImport = `import { spawn } from "node:child_process";
`

// hookListenersJS runs .hookd on tool calls: enforces deny/ask, applies rewrites/masks, and forwards hook context.
const hookListenersJS = `  const HOOK = __HOOK__;
  const pendingHookCtx = new Map();
  const hookCtxOf = (r) => [r?.systemMessage, r?.hookSpecificOutput?.additionalContext]
    .filter((s) => typeof s === "string" && s.trim() && !String(s).startsWith("rewrite: wrapped "))
    .map((s) => s.trim())
    .join("\n\n");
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
    const reply = await runHook("PreToolUse", call, 10000);
    const out = reply.hookSpecificOutput || {};
    if (out.permissionDecision === "deny" || out.permissionDecision === "ask") {
      return { block: true, reason: out.permissionDecisionReason || "denied by settings.json" };
    }
    if (out.updatedInput && typeof out.updatedInput === "object") {
      for (const k of Object.keys(event.input)) delete event.input[k];
      Object.assign(event.input, out.updatedInput);
    }
    const preCtx = hookCtxOf(reply);
    if (preCtx && event.toolCallId) pendingHookCtx.set(event.toolCallId, preCtx);
  });
  pi.on("tool_result", async (event) => {
    if (event.toolName === "handback") return;
    const text = (event.content || []).filter((c) => c && c.type === "text").map((c) => c.text).join("\n");
    const call = { tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input };
    const reply = event.isError
      ? await runHook("PostToolUseFailure", { ...call, error: text }, 15000)
      : await runHook("PostToolUse", { ...call, tool_response: text }, 15000);
    const masked = reply.hookSpecificOutput && reply.hookSpecificOutput.updatedToolOutput;
    const preCtx = event.toolCallId ? pendingHookCtx.get(event.toolCallId) : "";
    if (event.toolCallId) pendingHookCtx.delete(event.toolCallId);
    const postCtx = hookCtxOf(reply);
    const extra = [preCtx, postCtx].filter(Boolean).join("\n\n");
    if (typeof masked === "string" || extra) {
      const base = typeof masked === "string" ? masked : text;
      return { content: [{ type: "text", text: extra ? (base ? base + "\n\n" + extra : extra) : base }] };
    }
  });
`

// pacingListenersJS adds append-only turn_end Signal+Stop pacing and turn/deadline stops on tool_call.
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
  pi.on("turn_end", (event) => {
    if (!Array.isArray(event.toolResults) || event.toolResults.length === 0) return;
    const notes = [];
    const used = (typeof event.turnIndex === "number" ? event.turnIndex : (turn.turnIndex || 0)) + 1;
    if (turn.maxTurns > 0 && used >= turn.maxTurns) {
      notes.push("Tool-turn budget (" + used + "/" + turn.maxTurns + ") reached; do not call further tools—synthesize what you have gathered so far and return your final answer now.");
    }
    if (turn.deadlineMs > 0 && turn.startedAt > 0) {
      const elapsed = Date.now() - turn.startedAt;
      if (elapsed >= turn.deadlineMs * 0.8) {
        notes.push((elapsed / 1000).toFixed(1) + "s of " + (turn.deadlineMs / 1000).toFixed(1) + "s deadline elapsed (>=80%); return your final answer now.");
      } else if (elapsed >= turn.deadlineMs * 0.5) {
        notes.push((elapsed / 1000).toFixed(1) + "s of " + (turn.deadlineMs / 1000).toFixed(1) + "s deadline elapsed; wrap up remaining work promptly.");
      }
    }
    if (notes.length === 0) return;
    return {
      entries: [
        ...(Array.isArray(event.entries) ? event.entries : []),
        { type: "custom_message", customType: "harness-pacing", content: "Supervisor pacing notice: " + notes.join(" "), display: false },
      ],
    };
  });
`

// hookListeners is the listener source for hookBin; "" when no hook binary is wired.
func hookListeners(hookBin string) string {
	if hookBin == "" {
		return ""
	}
	return strings.Replace(hookListenersJS, "__HOOK__", strconv.Quote(hookBin), 1)
}

// poolExtSource is the warm worker's extension: hand-back, extra tools, turn-setup, hook listeners, and pacing.
func poolExtSource(hookBin string) string {
	listeners := hookListeners(hookBin)
	body := strings.TrimSuffix(poolHandbackExt, "}\n") + extraToolsSource(hookBin, true, true) + listeners + pacingListenersJS + "}\n"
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
  const CUSTOM = ["handback", "codemode", "run_goroutines", "glob", "websearch", "graph_slice", "ctx_search", "ctx_batch", "verify_changes", "run_script"];
  const ensureBase = () => {
    if (!baseTools) baseTools = pi.getActiveTools().filter((t) => !CUSTOM.includes(t));
  };
  const withReadExtras = (list) => {
    const out = [...list];
    if (out.includes("read") || out.includes("grep") || out.includes("find")) {
      for (const t of ["glob", "websearch", "graph_slice", "ctx_search"]) {
        if (!out.includes(t)) out.push(t);
      }
    }
    if (out.includes("bash")) {
      for (const t of ["run_goroutines", "ctx_batch", "verify_changes", "run_script"]) {
        if (!out.includes(t)) out.push(t);
      }
    }
    return out;
  };
  const drop = () => {
    ensureBase();
    for (const name of Object.keys(turn.env || {})) delete process.env[name];
    delete process.env.CODEMODE;
    pi.setActiveTools(withReadExtras(baseTools));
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
    const PASSTHROUGH = ["glob", "websearch", "graph_slice", "ctx_search", "run_goroutines", "ctx_batch", "verify_changes", "run_script"];
    let active = Array.isArray(cfg.allowed_tools)
      ? [...new Set([...baseTools.filter((t) => cfg.allowed_tools.includes(t)), ...cfg.allowed_tools.filter((t) => PASSTHROUGH.includes(t))])]
      : withReadExtras(baseTools);
    if (cfg.disallow_write) {
      active = active.filter((t) => t !== "write" && t !== "edit");
    }
    if (cfg.codemode === "on") {
      process.env.CODEMODE = "on";
      for (const t of ["codemode", "run_goroutines", "run_script"]) {
        if (!active.includes(t)) active.push(t);
      }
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
	for _, raw := range allowed {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if tok == "" {
			continue
		}
		hasEntry = true
		for _, n := range mapPiToolToken(tok) {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	if !hasEntry {
		return nil, false
	}
	return out, true
}

func mapPiToolToken(tok string) []string {
	switch tok {
	case "read":
		return []string{"read"}
	case "bash":
		return []string{"bash"}
	case "grep":
		return []string{"grep"}
	case "glob":
		return []string{"glob", "find", "ls"}
	case "find":
		return []string{"find", "ls"}
	case "ls":
		return []string{"ls"}
	case "edit", "multiedit", "notebookedit":
		return []string{"edit"}
	case "write":
		return []string{"write"}
	case "websearch", "web_search", "webfetch", "web":
		return []string{"websearch"}
	case "codemode":
		return []string{"codemode"}
	case "run_goroutines":
		return []string{"run_goroutines"}
	case "graph_slice":
		return []string{"graph_slice"}
	case "ctx_search":
		return []string{"ctx_search"}
	case "ctx_batch":
		return []string{"ctx_batch"}
	case "verify_changes":
		return []string{"verify_changes"}
	case "run_script":
		return []string{"run_script"}
	default:
		return nil
	}
}

func coldExtraTools(spec subagents.LaunchSpec) (wantSearch bool, wantGoroutines bool) {
	if !spec.Tools {
		return false, false
	}
	list, hasAllowed := piAllowedTools(spec.AllowedTools)
	if !hasAllowed {
		return true, true
	}
	wantSearch = slices.Contains(list, "read") || slices.Contains(list, "grep") ||
		slices.Contains(list, "glob") || slices.Contains(list, "websearch") ||
		slices.Contains(list, "graph_slice") || slices.Contains(list, "ctx_search")
	wantGoroutines = slices.Contains(list, "bash") || slices.Contains(list, "codemode") ||
		slices.Contains(list, "run_goroutines") || slices.Contains(list, "ctx_batch") ||
		slices.Contains(list, "verify_changes") || slices.Contains(list, "run_script")
	return wantSearch, wantGoroutines
}

// writeHandbackExt writes the per-run extension: handback schema, extra tools, hook listeners, and pacing.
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
	wantSearch, wantGoroutines := coldExtraTools(spec)
	extras := extraToolsSource(hookBin, wantSearch, wantGoroutines)
	listeners := hookListeners(hookBin)
	pacing := ""
	if spec.Tools && (maxTurns > 0 || deadlineMS > 0) {
		pacing = pacingListenersJS
	}
	if len(spec.OutputSchema) == 0 && extras == "" && listeners == "" && pacing == "" {
		return "", nil
	}
	src := fmt.Sprintf(handbackExtTmpl, def, maxTurns, deadlineMS, extras, listeners, pacing)
	if extras != "" || listeners != "" {
		src = hookImport + src
	}
	path := filepath.Join(dir, "handback.js")
	if err := fsx.WriteAtomic(path, []byte(src), 0o600); err != nil {
		return "", fmt.Errorf("pi: write handback extension: %w", err)
	}
	return path, nil
}
