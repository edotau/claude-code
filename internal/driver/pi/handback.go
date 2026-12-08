package pi

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"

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

// handbackExtTmpl registers the tool; terminate skips the follow-up LLM call, details carry the validated arguments.
const handbackExtTmpl = `const def = %s;
export default function (pi) {
  pi.registerTool({ ...def, async execute(_id, params) {
    return { content: [{ type: "text", text: "Hand-back recorded." }], details: params, terminate: true };
  } });
}
`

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

// poolHandbackExt is loaded by every warm worker; a new session drops the turn's tools and system text, so none leaks.
const poolHandbackExt = `export default function (pi) {
  let turn = {};
  const drop = () => {
    for (const name of Object.keys(turn.env || {})) delete process.env[name];
    delete process.env.CODEMODE;
    pi.setActiveTools(pi.getActiveTools().filter((t) => t !== "handback" && t !== "codemode"));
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
  pi.registerCommand("` + poolSetupCmd + `", { description: "Set this turn's system text, trace headers, codemode, and optional handback schema", handler: async (args) => {
    const cfg = JSON.parse(args);
    turn = { system: cfg.system, headers: cfg.headers, env: cfg.env || {} };
    Object.assign(process.env, turn.env);
    if (cfg.codemode === "on") {
      process.env.CODEMODE = "on";
      pi.setActiveTools([...new Set([...pi.getActiveTools(), "codemode"])]);
    }
    if (cfg.handback) registerHandback(cfg.handback);
  } });
  pi.registerCommand("` + poolHandbackCmd + `", { description: "Register handback for this turn", handler: async (args) => {
    registerHandback(JSON.parse(args));
  } });
}
`

// poolSetupPrompt builds one /turn-setup RPC prompt carrying system text, trace headers, codemode, and handback.
func poolSetupPrompt(req PoolRequest) (string, error) {
	setup := struct {
		System   string            `json:"system,omitempty"`
		Headers  map[string]string `json:"headers,omitempty"`
		Env      map[string]string `json:"env,omitempty"` // set in the worker for this turn, so a child dispatch names its parent
		CodeMode string            `json:"codemode,omitempty"`
		Handback json.RawMessage   `json:"handback,omitempty"`
	}{System: req.System, CodeMode: req.CodeMode}
	if req.Dispatch != "" || req.AgentType != "" {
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

// writeHandbackExt writes the per-run extension registering handback with schema as its parameters.
func writeHandbackExt(dir string, schema []byte) (string, error) {
	def, err := newHandbackDef(schema)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "handback.js")
	if err := fsx.WriteAtomic(path, fmt.Appendf(nil, handbackExtTmpl, def), 0o600); err != nil {
		return "", fmt.Errorf("pi: write handback extension: %w", err)
	}
	return path, nil
}
