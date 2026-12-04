package install

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
)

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

// SeedDocument builds the starter settings.json from the embedded template, then sets hooks and the statusline to
// the installed binaries; a path under home is written as "$HOME/..." so no user name is in it.
func SeedDocument(hookBin, harnessBin, home string, events []string) ([]byte, error) {
	doc := map[string]any{}
	if err := json.Unmarshal(assets.SettingsTemplate(), &doc); err != nil {
		return nil, fmt.Errorf("settings template: %w", err)
	}
	doc["statusLine"] = statusLine{Type: "command", Command: shellPath(harnessBin, home) + " statusline"}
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
