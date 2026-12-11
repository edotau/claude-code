package pi

import (
	"encoding/json"
	"fmt"
	"path/filepath"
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
// validated arguments. The second verb is the hook listeners, or nothing.
const handbackExtTmpl = `const def = %s;
export default function (pi) {
  if (def) pi.registerTool({ ...def, async execute(_id, params) {
    return { content: [{ type: "text", text: "Hand-back recorded." }], details: params, terminate: true };
  } });
%s}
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

// hookListeners is the listener source for hookBin; "" when no hook binary is wired.
func hookListeners(hookBin string) string {
	if hookBin == "" {
		return ""
	}
	return strings.Replace(hookListenersJS, "__HOOK__", strconv.Quote(hookBin), 1)
}

// poolExtSource is the warm worker's extension: the hand-back and turn-setup commands, then the hook listeners.
func poolExtSource(hookBin string) string {
	listeners := hookListeners(hookBin)
	if listeners == "" {
		return poolHandbackExt
	}
	return hookImport + strings.TrimSuffix(poolHandbackExt, "}\n") + listeners + "}\n"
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
  pi.on("before_agent_start", (event) => (turn.system ? { systemPrompt: event.systemPrompt + "\n\n" + turn.system } : undefined));
  pi.on("before_provider_headers", (event) => { Object.assign(event.headers, turn.headers || {}); });
  pi.registerCommand("` + poolSetupCmd + `", { description: "Set this turn's system text, trace headers, codemode, tools, and optional handback schema", handler: async (args) => {
    ensureBase();
    const cfg = JSON.parse(args);
    turn = { system: cfg.system, headers: cfg.headers, env: cfg.env || {} };
    Object.assign(process.env, turn.env);
    let active = [...baseTools];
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

// poolSetupPrompt builds one /turn-setup RPC prompt carrying system text, trace headers, codemode, tools, and handback.
func poolSetupPrompt(req PoolRequest) (string, error) {
	setup := struct {
		System        string            `json:"system,omitempty"`
		Headers       map[string]string `json:"headers,omitempty"`
		Env           map[string]string `json:"env,omitempty"` // set in the worker for this turn, so a child dispatch names its parent
		CodeMode      string            `json:"codemode,omitempty"`
		DisallowWrite bool              `json:"disallow_write,omitempty"`
		Handback      json.RawMessage   `json:"handback,omitempty"`
	}{
		System:        req.System,
		CodeMode:      req.CodeMode,
		DisallowWrite: req.ReadOnly || disallowsWriteTools(req.DisallowedTools),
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

// writeHandbackExt writes the per-run extension: handback with schema as its parameters (when one is given) and
// the hook listeners (when hookBin is set). It returns "" when the run needs neither.
func writeHandbackExt(dir string, schema []byte, hookBin string) (string, error) {
	def := []byte("null")
	if len(schema) > 0 {
		var err error
		if def, err = newHandbackDef(schema); err != nil {
			return "", err
		}
	}
	listeners := hookListeners(hookBin)
	if len(schema) == 0 && listeners == "" {
		return "", nil
	}
	src := fmt.Sprintf(handbackExtTmpl, def, listeners)
	if listeners != "" {
		src = hookImport + src
	}
	path := filepath.Join(dir, "handback.js")
	if err := fsx.WriteAtomic(path, []byte(src), 0o600); err != nil {
		return "", fmt.Errorf("pi: write handback extension: %w", err)
	}
	return path, nil
}
