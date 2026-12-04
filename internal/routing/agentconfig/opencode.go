package agentconfig

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"reflect"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

var _ = schemas.Register(schemas.Format{
	Name: "opencode-overlay", Owner: "internal/routing/agentconfig", Kind: schemas.Derived,
	Glob:    func() string { return filepath.Join(opencodeOverlayDir(), "*.json") },
	Version: 1, Keep: "re-rendered from the template on every launch; opencode reads it, so no schema field",
})

// OpencodeV2 reports whether the installed opencode is 2.x; the opencode driver sets it (agentconfig cannot import it).
var OpencodeV2 = func() bool { return false }

// opencodeOverlayDir is state/harness/opencode: the only place the harness writes for opencode.
func opencodeOverlayDir() string { return filepath.Join(paths.StateDir(), "opencode") }

// OpencodeOverlayRendered computes the overlay's two files unwritten: table models in, the applied theme kept.
func OpencodeOverlayRendered(models func() (string, string, bool)) (cfgPath string, cfgBody []byte, tuiPath string, tuiBody []byte, err error) {
	dir := opencodeOverlayDir()
	v2 := OpencodeV2()
	cfgBody = applyOpencodeTableModels(assets.OpencodeConfigTemplate(), models, v2)
	tuiTemplate := assets.OpencodeTUITemplate()
	cfgPath = filepath.Join(dir, "opencode.json")
	tuiPath = filepath.Join(dir, "tui.json")
	fallbackPath := ""
	if v2 {
		fallbackPath = tuiPath
		tuiPath = filepath.Join(dir, "cli.json")
		tuiTemplate = opencodeCLITemplate(tuiTemplate)
	}
	if tuiBody, err = preserveAppliedTheme(tuiPath, fallbackPath, tuiTemplate); err != nil {
		return "", nil, "", nil, err
	}
	return cfgPath, cfgBody, tuiPath, tuiBody, nil
}

// applyOpencodeTableModels sets model/small_model from the routing table and skills roots, native V2 shape on 2.x.
func applyOpencodeTableModels(cfgBody []byte, models func() (string, string, bool), v2 bool) []byte {
	var doc map[string]any
	if json.Unmarshal(cfgBody, &doc) != nil {
		return cfgBody
	}
	roots := OpencodeSkillRoots("")
	if len(roots) > 0 {
		doc["skills"] = map[string]any{"paths": roots}
	}
	mainModel, smallModel, hasModels := models()
	if hasModels {
		doc["model"], doc["small_model"] = mainModel, smallModel
	}
	if v2 {
		toOpencodeV2Overlay(doc, roots)
	}
	out, ok := encodeOverlayJSON(doc)
	if !ok {
		return cfgBody
	}
	return out
}

// toOpencodeV2Overlay rewrites the template's V1 keys into OpenCode 2's native config shape.
func toOpencodeV2Overlay(doc map[string]any, roots []string) {
	doc["$schema"] = "https://opencode.ai/v2/config.json"
	if _, ok := doc["autoupdate"]; ok {
		doc["update"] = "disable"
		delete(doc, "autoupdate")
	}
	if p, ok := doc["permission"].(string); ok {
		doc["permissions"] = []any{map[string]any{"action": "*", "resource": "*", "effect": p}}
		delete(doc, "permission")
	}
	if sm, ok := doc["small_model"].(string); ok && sm != "" {
		doc["agents"] = map[string]any{"title": map[string]any{"model": sm}}
		delete(doc, "small_model")
	}
	if len(roots) > 0 {
		doc["skills"] = roots
	}
	if mcp, ok := doc["mcp"].(map[string]any); ok {
		doc["mcp"] = map[string]any{"servers": v2OverlayMCP(mcp)}
	}
	if prov, ok := doc["provider"].(map[string]any); ok {
		doc["providers"] = v2OverlayProviders(prov)
		delete(doc, "provider")
	}
}

func v2OverlayMCP(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for name, raw := range in {
		e, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		n := make(map[string]any, len(e))
		for k, v := range e {
			if k == "enabled" {
				n["disabled"] = v == false
				continue
			}
			n[k] = v
		}
		out[name] = n
	}
	return out
}

func v2OverlayProviders(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for pid, raw := range in {
		p, ok := raw.(map[string]any)
		if !ok {
			out[pid] = raw
			continue
		}
		np := make(map[string]any, len(p))
		for k, v := range p {
			if k == "models" {
				np[k] = v2OverlayModels(v)
				continue
			}
			np[k] = v
		}
		out[pid] = np
	}
	return out
}

func v2OverlayModels(raw any) any {
	in, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	out := make(map[string]any, len(in))
	for id, mv := range in {
		m, ok := mv.(map[string]any)
		if !ok {
			out[id] = mv
			continue
		}
		nm := make(map[string]any, len(m))
		for k, v := range m {
			if k == "options" {
				nm["settings"] = v
				continue
			}
			nm[k] = v
		}
		out[id] = nm
	}
	return out
}

// v2CLIKeybinds maps the embedded V1 tui.json keybind names onto OpenCode 2's cli.json names.
var v2CLIKeybinds = map[string]string{
	"command_list":   "command.palette.show",
	"messages_first": "session.first",
	"messages_last":  "session.last",
	"variant_list":   "variant.list",
}

// opencodeCLITemplate converts the embedded V1 tui.json template into OpenCode 2's cli.json shape.
func opencodeCLITemplate(tuiTemplate []byte) []byte {
	var doc map[string]any
	if json.Unmarshal(tuiTemplate, &doc) != nil {
		return tuiTemplate
	}
	out := map[string]any{"$schema": "https://opencode.ai/v2/cli.json"}
	if theme, ok := doc["theme"].(string); ok && theme != "" {
		out["theme"] = map[string]any{"name": theme}
	}
	if kb, ok := doc["keybinds"].(map[string]any); ok {
		v2kb := make(map[string]any, len(kb))
		for k, v := range kb {
			if nk, mapped := v2CLIKeybinds[k]; mapped {
				v2kb[nk] = v
			} else {
				v2kb[k] = v
			}
		}
		out["keybinds"] = v2kb
	}
	if encoded, ok := encodeOverlayJSON(out); ok {
		return encoded
	}
	return tuiTemplate
}

// OpencodeSkillRoots lists each skill under one root (opencode loads a doubled skill racily): global, then project.
func OpencodeSkillRoots(workDir string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		if u, uerr := user.Current(); uerr == nil {
			home = u.HomeDir
		}
	}
	seen := map[string]bool{}
	roots := skillRootPair(filepath.Join(paths.ConfigDir(), "skills"), filepath.Join(home, ".agents", "skills"), seen)
	for dir := workDir; workDir != "" && dir != home && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		roots = append(roots, skillRootPair(filepath.Join(dir, ".claude", "skills"), filepath.Join(dir, ".agents", "skills"), seen)...)
	}
	return roots
}

// skillRootPair is own, its hidden subdirs (a scan skips them), and each shared dir entry not yet seen.
func skillRootPair(own, shared string, seen map[string]bool) []string {
	roots := ownSkillRoots(own, seen)
	entries, _ := os.ReadDir(shared)
	for _, e := range entries {
		dir := filepath.Join(shared, e.Name())
		real := skillReal(dir)
		if real == "" || seen["real:"+real] || seen["name:"+e.Name()] {
			continue
		}
		seen["real:"+real], seen["name:"+e.Name()] = true, true
		roots = append(roots, dir)
	}
	return roots
}

// ownSkillRoots is own (when present) and its hidden subdirs, marking every skill in own as seen.
func ownSkillRoots(own string, seen map[string]bool) []string {
	var roots []string
	if fi, err := os.Stat(own); err == nil && fi.IsDir() {
		roots = append(roots, own)
	}
	ownEntries, _ := os.ReadDir(own)
	for _, e := range ownEntries {
		if real := skillReal(filepath.Join(own, e.Name())); real != "" {
			seen["real:"+real], seen["name:"+e.Name()] = true, true
		}
		if e.Name()[0] == '.' && e.IsDir() {
			roots = append(roots, filepath.Join(own, e.Name()))
		}
	}
	return roots
}

// skillReal is dir's resolved path when it is or holds a SKILL.md, else "" (a dangling or empty entry hides nothing).
func skillReal(dir string) string {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	found := false
	_ = filepath.WalkDir(real, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "SKILL.md" {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	if !found {
		return ""
	}
	return real
}

// encodeOverlayJSON renders doc as the overlay files' two-space JSON (trailing newline) without HTML escaping.
func encodeOverlayJSON(doc any) ([]byte, bool) {
	out, err := textutil.MarshalIndentNoEscape(doc)
	return append(out, '\n'), err == nil
}

// WriteOpencodeOverlay writes opencode.json and cli.json (2.x) or tui.json (1.x); an applied theme survives.
func WriteOpencodeOverlay(models func() (string, string, bool)) (cfg, tui string, err error) {
	if err := os.MkdirAll(opencodeOverlayDir(), 0o700); err != nil {
		return "", "", err
	}
	lockName := "tui.json"
	if OpencodeV2() {
		lockName = "cli.json"
	}
	// The lock spans the theme read and the cli/tui write, so a concurrent writer's theme isn't reverted.
	err = paths.WithFileLock(filepath.Join(opencodeOverlayDir(), lockName), func() error {
		cfgPath, cfgBody, tuiPath, tuiBody, err := OpencodeOverlayRendered(models)
		if err != nil {
			return err
		}
		if _, err := paths.WriteIfChanged(cfgPath, cfgBody, 0o600); err != nil {
			return err
		}
		cfg, tui = cfgPath, tuiPath
		_, err = paths.WriteIfChanged(tuiPath, tuiBody, 0o600)
		return err
	})
	if err != nil {
		return "", "", err
	}
	return cfg, tui, nil
}

// preserveAppliedTheme overrides the template's "theme" with path's (or fallbackPath's when path is absent).
func preserveAppliedTheme(path, fallbackPath string, template []byte) ([]byte, error) {
	cur, existed, err := readThemeSource(path, fallbackPath)
	if err != nil || !existed {
		return template, err
	}
	var curDoc, next map[string]any
	if json.Unmarshal(cur, &curDoc) != nil || json.Unmarshal(template, &next) != nil {
		return template, nil
	}
	theme, ok := preservedTheme(curDoc["theme"], next["theme"])
	if !ok || reflect.DeepEqual(next["theme"], theme) {
		return template, nil
	}
	next["theme"] = theme
	if out, ok := encodeOverlayJSON(next); ok {
		return out, nil
	}
	return template, nil
}

// readThemeSource reads path, falling back to fallbackPath when path does not exist yet.
func readThemeSource(path, fallbackPath string) ([]byte, bool, error) {
	cur, existed, err := ReadExisting(path)
	if err != nil || existed || fallbackPath == "" {
		return cur, existed, err
	}
	return ReadExisting(fallbackPath)
}

// preservedTheme extracts cur in the shape template expects (V2 object or V1 string).
func preservedTheme(cur, tmpl any) (any, bool) {
	if _, wantObj := tmpl.(map[string]any); wantObj {
		if m, ok := cur.(map[string]any); ok {
			if name, ok := m["name"].(string); ok && name != "" {
				return m, true
			}
		}
		if s, ok := cur.(string); ok && s != "" {
			return map[string]any{"name": s}, true
		}
		return nil, false
	}
	s, ok := cur.(string)
	return s, ok && s != ""
}
