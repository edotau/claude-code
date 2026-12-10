package install

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
)

// settingsSchema is the JSON schema Claude Code's settings files declare.
const settingsSchema = "https://json.schemastore.org/claude-code-settings.json"

type hookCommand struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

type hookGroup struct {
	Hooks []hookCommand `json:"hooks"`
}

type statusLine struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Padding int    `json:"padding"`
}

// SeedDocument builds the starter settings.json: the schema, the status line and one hook entry per event. Template
// keys reach a session through the launch snapshot, so the user file repeats none. A home path is written "$HOME/...".
func SeedDocument(hookBin, harnessBin, home string, events []string) ([]byte, error) {
	doc := map[string]any{
		"$schema":    settingsSchema,
		"statusLine": statusLine{Type: "command", Command: shellPath(harnessBin, home) + " statusline"},
	}
	if len(events) > 0 {
		hooks := make(map[string][]hookGroup, len(events))
		for _, ev := range events {
			cmd := hookCommand{Type: "command", Command: shellPath(hookBin, home) + " " + ev}
			hooks[ev] = []hookGroup{{Hooks: []hookCommand{cmd}}}
		}
		doc["hooks"] = hooks
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// shellPath double-quotes a path for sh and escapes it, except a leading $HOME, which the shell must expand.
func shellPath(path, home string) string {
	prefix := ""
	if home != "" {
		if rel, err := filepath.Rel(home, path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
			prefix, path = "$HOME/", rel
		}
	}
	return `"` + prefix + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(path) + `"`
}
