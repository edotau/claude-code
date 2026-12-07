package pi

import (
	"encoding/json"
	"fmt"
	"path/filepath"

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

// poolSystemCmd is the worker extension command that appends a system prompt for the current turn.
const poolSystemCmd = "turn-system"

// poolHandbackExt is loaded by every warm worker; a new session drops the turn's tool and system text, so none leaks.
const poolHandbackExt = `export default function (pi) {
  let system = "";
  const drop = () => pi.setActiveTools(pi.getActiveTools().filter((t) => t !== "handback"));
  pi.on("session_start", () => { system = ""; drop(); });
  pi.on("before_agent_start", (event) => (system ? { systemPrompt: event.systemPrompt + "\n\n" + system } : undefined));
  pi.registerCommand("` + poolSystemCmd + `", { description: "Append a system prompt for this turn", handler: async (args) => {
    system = JSON.parse(args);
  } });
  pi.registerCommand("` + poolHandbackCmd + `", { description: "Register handback for this turn", handler: async (args) => {
    pi.registerTool({ ...JSON.parse(args), async execute(_id, params) {
      return { content: [{ type: "text", text: "Hand-back recorded." }], details: params, terminate: true };
    } });
    pi.setActiveTools([...new Set([...pi.getActiveTools(), "handback"])]);
  } });
}
`

// poolHandbackPrompt is the RPC prompt that makes handback available for one turn with the given schema.
func poolHandbackPrompt(schema []byte) (string, error) {
	def, err := newHandbackDef(schema)
	if err != nil {
		return "", err
	}
	return "/" + poolHandbackCmd + " " + string(def), nil
}

// poolSystemPrompt is the RPC prompt that appends text to the system prompt for one turn, as --append-system-prompt does.
func poolSystemPrompt(text string) (string, error) {
	enc, err := json.Marshal(text)
	return "/" + poolSystemCmd + " " + string(enc), err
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
