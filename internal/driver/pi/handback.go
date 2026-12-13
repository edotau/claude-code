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

// extraToolsJS registers run_goroutines, glob, and websearch on Pi workers so Explore and claude get native tools.
const extraToolsJS = `  const CC_BIN = process.env.CLAUDE_CODE_BIN || __CC__;
  const runProc = (bin, argv, stdin, timeout) => new Promise((resolve) => {
    try {
      let stdout = "", stderr = "";
      const child = spawn(bin, argv, { cwd: process.cwd(), env: process.env, stdio: ["pipe", "pipe", "pipe"], timeout });
      child.stdout.on("data", (c) => (stdout += c));
      child.stderr.on("data", (c) => (stderr += c));
      child.on("error", (e) => resolve({ code: -1, stdout, stderr: String(e) }));
      child.on("close", (code) => resolve({ code: code ?? -1, stdout, stderr }));
      child.stdin.on("error", () => {});
      if (stdin !== null) child.stdin.end(stdin); else child.stdin.end();
    } catch (e) { resolve({ code: -1, stdout: "", stderr: String(e) }); }
  });
  if (__WANT_SEARCH__) {
    pi.registerTool({
      name: "glob",
      label: "Glob",
      description: "Fast file pattern matching across the repository respecting .gitignore (e.g. \"**/*.go\", \"agents/*.md\").",
      promptSnippet: "Match file paths by glob pattern",
      parameters: {
        type: "object",
        required: ["pattern"],
        properties: {
          pattern: { type: "string", description: "Glob pattern to match files against" },
          path: { type: "string", description: "Optional directory to search within (defaults to cwd)" },
          limit: { type: "integer", description: "Maximum matching paths to return (default 200)" }
        }
      },
      async execute(_id, params) {
        const pat = String((params && params.pattern) || "*").trim() || "*";
        const dir = String((params && params.path) || "").trim();
        const cap = Math.min(Math.max(1, Number(params && params.limit) || 200), 1000);
        const argv = ["--files", "--hidden", "-g", "!.git", "-g", pat];
        if (dir) argv.push(dir);
        const ran = await runProc("rg", argv, null, 15000);
        if (ran.code !== 0 && ran.code !== 1) {
          return { content: [{ type: "text", text: (ran.stderr || "").trim() || ("glob exit " + ran.code) }], isError: true };
        }
        const all = (ran.stdout || "").split("\n").map((s) => s.trim()).filter(Boolean);
        const shown = all.slice(0, cap);
        if (all.length > cap) shown.push("[truncated: showing " + cap + " of " + all.length + " matches]");
        return { content: [{ type: "text", text: shown.length > 0 ? shown.join("\n") : "no matches" }] };
      }
    });
    pi.registerTool({
      name: "websearch",
      label: "Web Search",
      description: "Search the web via the harness Tavily/Brave router for documentation, releases, issues, and facts.",
      promptSnippet: "Search public web pages and documentation",
      parameters: {
        type: "object",
        required: ["query"],
        properties: {
          query: { type: "string", description: "Search query string" },
          include_domain: { type: "string", description: "Optional comma-separated domains to restrict results to" },
          exclude_domain: { type: "string", description: "Optional comma-separated domains to exclude" },
          max: { type: "integer", description: "Maximum results (default 5)" },
          answer: { type: "boolean", description: "Include a synthesized summary when supported" }
        }
      },
      async execute(_id, params) {
        const q = String((params && params.query) || "").trim();
        if (!q) return { content: [{ type: "text", text: "websearch: query is required" }], isError: true };
        const argv = ["network", "websearch", q];
        if (params && params.include_domain) argv.push("--include-domain", String(params.include_domain));
        if (params && params.exclude_domain) argv.push("--exclude-domain", String(params.exclude_domain));
        if (params && params.max) argv.push("--max", String(Math.max(1, Number(params.max) || 5)));
        if (params && params.answer) argv.push("--answer");
        const ran = await runProc(CC_BIN, argv, null, 30000);
        const text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    if (typeof extraTools !== "undefined") extraTools.push("glob", "websearch");
  }
  if (__WANT_GOROUTINES__) {
    pi.registerTool({
      name: "run_goroutines",
      label: "Run Goroutines",
      description: "Run non-sequential tasks concurrently in Go goroutines as a barrier-free DAG inside this single agent (no subagent overhead). Tasks declare key, optional after/owns, and script (reading CODEMODE_DEPS), call (<server>.<tool>), slice, or prompt.",
      promptSnippet: "Run independent scripts, slices, or tool calls concurrently in Go goroutines",
      parameters: {
        type: "object",
        required: ["tasks"],
        properties: {
          concurrency: { type: "integer", description: "Max concurrent goroutines (default 8)" },
          policy: { type: "string", enum: ["all", "fail_fast", "best_effort"], description: "Failure policy" },
          timeout_ms: { type: "integer", description: "Overall wall-clock timeout in ms" },
          tasks: {
            type: "array",
            items: {
              type: "object",
              required: ["key"],
              properties: {
                key: { type: "string" },
                after: { type: "array", items: { type: "string" } },
                owns: { type: "array", items: { type: "string" } },
                read_only: { type: "boolean" },
                language: { type: "string", enum: ["bash", "sh", "python", "javascript", "go"] },
                script: { type: "string" },
                call: { type: "string" },
                args: { type: "object" },
                slice: {
                  type: "object",
                  properties: {
                    target: { type: "string" },
                    targets: { type: "array", items: { type: "string" } },
                    grep: { type: "string" },
                    fixed_strings: { type: "boolean" },
                    limit: { type: "integer" },
                    max_lines: { type: "integer" },
                    context_lines: { type: "integer" },
                    callers: { type: "integer" },
                    no_callers: { type: "boolean" },
                    tests: { type: "boolean" }
                  }
                },
                prompt: { type: "string" },
                system_prompt: { type: "string" },
                timeout_ms: { type: "integer" }
              }
            }
          }
        }
      },
      async execute(_id, params) {
        const timeout = Math.min(Math.max(1000, Number(params && params.timeout_ms) || 120000), 600000) + 10000;
        const ran = await runProc(CC_BIN, ["agents", "codemode", "--goroutines", "-"], JSON.stringify(params || {}), timeout);
        let text = (ran.stdout || "").trim() || (ran.stderr || "").trim() || ("exit " + ran.code);
        try {
          const doc = JSON.parse(ran.stdout);
          if (doc && Array.isArray(doc.tasks)) {
            const lines = ["goroutines: status=" + doc.status + " tasks=" + doc.tasks.length + " duration_ms=" + (doc.duration_ms || 0)];
            for (const t of doc.tasks) {
              lines.push("--- [" + t.key + "] status=" + t.status + " (" + (t.duration_ms || 0) + "ms) ---");
              if (t.error) lines.push("error: " + t.error);
              if (t.output && typeof t.output.stdout === "string" && t.output.stdout.trim()) lines.push(t.output.stdout.trim());
              else if (t.output !== undefined && t.output !== null) lines.push(JSON.stringify(t.output));
            }
            text = lines.join("\n");
          }
        } catch {}
        return { content: [{ type: "text", text }], isError: ran.code !== 0 };
      }
    });
    if (typeof extraTools !== "undefined") extraTools.push("run_goroutines");
  }
`

func extraToolsSource(hookBin string, wantSearch, wantGoroutines bool) string {
	if !wantSearch && !wantGoroutines {
		return ""
	}
	ccBin := "claude-code"
	if hookBin != "" {
		ccBin = filepath.Join(filepath.Dir(hookBin), "claude-code")
	}
	r := strings.NewReplacer(
		"__CC__", strconv.Quote(ccBin),
		"__WANT_SEARCH__", strconv.FormatBool(wantSearch),
		"__WANT_GOROUTINES__", strconv.FormatBool(wantGoroutines),
	)
	return r.Replace(extraToolsJS)
}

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
  const CUSTOM = ["handback", "codemode", "run_goroutines", "glob", "websearch"];
  const ensureBase = () => {
    if (!baseTools) baseTools = pi.getActiveTools().filter((t) => !CUSTOM.includes(t));
  };
  const withReadExtras = (list) => {
    const out = [...list];
    if (out.includes("read") || out.includes("grep") || out.includes("find")) {
      if (!out.includes("glob")) out.push("glob");
      if (!out.includes("websearch")) out.push("websearch");
    }
    if (out.includes("bash") && !out.includes("run_goroutines")) out.push("run_goroutines");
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
    let active = Array.isArray(cfg.allowed_tools)
      ? [...new Set([...baseTools.filter((t) => cfg.allowed_tools.includes(t)), ...cfg.allowed_tools.filter((t) => ["glob", "websearch", "run_goroutines"].includes(t))])]
      : withReadExtras(baseTools);
    if (cfg.disallow_write) {
      active = active.filter((t) => t !== "write" && t !== "edit");
    }
    if (cfg.codemode === "on" && !active.includes("run_goroutines")) {
      active.push("run_goroutines");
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
		slices.Contains(list, "glob") || slices.Contains(list, "websearch")
	wantGoroutines = slices.Contains(list, "bash") || slices.Contains(list, "codemode") ||
		slices.Contains(list, "run_goroutines")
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
