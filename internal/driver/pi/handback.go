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

// writeHandbackExt writes the per-run extension registering handback with schema as its parameters.
func writeHandbackExt(dir string, schema []byte) (string, error) {
	if !json.Valid(schema) {
		return "", fmt.Errorf("pi: output schema is not JSON")
	}
	def, err := json.Marshal(handbackDef{Name: handbackTool, Label: "Handback",
		Description:      "Return the final result of this task as typed arguments.",
		PromptSnippet:    "Hand back the final result as typed arguments",
		PromptGuidelines: []string{"Call handback exactly once, as your last action, with the final result as its arguments."},
		Parameters:       schema})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "handback.js")
	if err := fsx.WriteAtomic(path, fmt.Appendf(nil, handbackExtTmpl, def), 0o600); err != nil {
		return "", fmt.Errorf("pi: write handback extension: %w", err)
	}
	return path, nil
}
