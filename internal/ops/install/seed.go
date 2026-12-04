package install

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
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

type seedDoc struct {
	Hooks      map[string][]hookGroup `json:"hooks,omitempty"`
	StatusLine statusLine             `json:"statusLine"`
}

// SeedDocument builds the starter settings.json: one hook entry per event plus the status line, nothing else.
// An empty events list omits the hooks object. Paths under home are written as "$HOME/..." so no user name is embedded.
func SeedDocument(hookBin, harnessBin, home string, events []string) ([]byte, error) {
	doc := seedDoc{StatusLine: statusLine{Type: "command", Command: shellPath(harnessBin, home) + " statusline"}}
	if len(events) > 0 {
		doc.Hooks = make(map[string][]hookGroup, len(events))
	}
	for _, ev := range events {
		cmd := hookCommand{Type: "command", Command: shellPath(hookBin, home) + " " + ev}
		doc.Hooks[ev] = []hookGroup{{Hooks: []hookCommand{cmd}}}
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

// shellPath double-quotes a path for sh; a path under home keeps $HOME unquoted-in-effect so the shell expands it.
func shellPath(path, home string) string {
	prefix := ""
	if home != "" {
		if rel, err := filepath.Rel(home, path); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
			prefix, path = "$HOME/", rel
		}
	}
	return `"` + prefix + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(path) + `"`
}
