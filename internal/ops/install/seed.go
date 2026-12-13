package install

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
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

// Seed is what a settings.json is built from.
type Seed struct {
	Layers     []byte // the frozen settings written into the file (vendorcfg.ClaudeLayers); nil leaves them out
	HookBin    string
	HarnessBin string
	Home       string   // paths under it read "$HOME/..."
	ModsDir    string   // absolute plugin folder, since the host expands no variable in an env value; "" leaves it out
	Events     []string // one hook entry each
}

// seedUnit is one indent level of a file this package writes.
const seedUnit = "  "

// SeedDocument builds settings.json: the frozen layers over the user keys (assets.UserSettings), the schema, the status
// line, one hook entry per event and the mods plugin folder, top-level keys in the schema's order. "model" is left
// out: the /model picker saves its pick there, for every session on the machine.
func SeedDocument(in Seed) ([]byte, error) {
	raw := assets.UserSettings()
	if in.Layers != nil {
		var err error
		if raw, err = assets.MergeSettings(raw, in.Layers); err != nil {
			return nil, err
		}
	}
	doc := map[string]any{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("user settings: %w", err)
	}
	delete(doc, "model")
	doc["$schema"] = settingsSchema
	doc["statusLine"] = statusLine{Type: "command", Command: shellPath(in.HarnessBin, in.Home) + " statusline"}
	if in.ModsDir != "" {
		env, _ := doc["env"].(map[string]any)
		if env == nil {
			env = map[string]any{}
			doc["env"] = env
		}
		env[paths.PluginDirsEnv] = in.ModsDir
	}
	if len(in.Events) > 0 {
		hooks := make(map[string][]hookGroup, len(in.Events))
		for _, ev := range in.Events {
			cmd := hookCommand{Type: "command", Command: shellPath(in.HookBin, in.Home) + " " + ev}
			hooks[ev] = []hookGroup{{Hooks: []hookCommand{cmd}}}
		}
		doc["hooks"] = hooks
	}
	top := make([]member, 0, len(doc))
	for _, key := range slices.Sorted(maps.Keys(doc)) {
		top = append(top, member{key, encode(doc[key], seedUnit, seedUnit)})
	}
	return append(writeObject(ordered(top), seedUnit, 0), '\n'), nil
}

// ordered is ms in the order the settings schema lists its keys; a key the schema lacks follows them, in place.
func ordered(ms []member) []member {
	order := assets.SettingsOrder()
	rank := func(m member) int {
		if i := slices.Index(order, m.key); i >= 0 {
			return i
		}
		return len(order)
	}
	out := slices.Clone(ms)
	slices.SortStableFunc(out, func(a, b member) int { return cmp.Compare(rank(a), rank(b)) })
	return out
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
