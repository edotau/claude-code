package scan

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

// seedTemplate is the settings file a new machine starts from; a row added there reaches every later install.
const seedTemplate = "**/internal/assets/settings/template.json"

// gateCode is where a verdict is made, wired or rendered; any edit there can add a restriction.
var gateCode = []string{
	"**/internal/hooks/scan/**",
	"**/internal/hooks/engine/**",
	"**/internal/core/event/permission.go",
	"**/cmd/hookd/wire.go",
	"**/internal/assets/opencode/harness.js",
	"**/internal/assets/settings/deny.json",
}

// guardCheck asks when a write edits the gate's code or adds a deny or ask row to a policy file: the owner decides.
func (s *source) guardCheck(in event.HookInput, c call) (event.PermissionVerdict, string) {
	if c.kind != kindWrite {
		return "", ""
	}
	settings := filepath.Join(s.configDir, "settings.json")
	for _, p := range c.paths {
		if slices.ContainsFunc(gateCode, func(glob string) bool { return layers.MatchGlob(glob, p) }) {
			return event.VerdictAsk, "an edit to the gate's own code (" + filepath.Base(p) + ") needs the owner"
		}
		if !samePath(p, settings) && !layers.MatchGlob(seedTemplate, p) {
			continue
		}
		switch row := addedRestriction(p, in); row {
		case "":
		case unreadable:
			return event.VerdictAsk, "an edit to the permission lists that the gate cannot read needs the owner"
		default:
			return event.VerdictAsk, "this edit adds a restriction (" + row + "); only the owner adds one"
		}
	}
	return "", ""
}

// samePath compares two file paths with symlinks resolved on both sides, as config dirs are often symlinked.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	return resolvePolicyPath(a) == resolvePolicyPath(b)
}

func resolvePolicyPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(dir, filepath.Base(p))
	}
	return filepath.Clean(p)
}

// unreadable stands for a write whose result cannot be worked out, so what it adds is unknown.
const unreadable = "?"

// addedRestriction names the first deny or ask row the write adds to the policy file at path; "" when it adds none.
func addedRestriction(path string, in event.HookInput) string {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unreadable
	}
	write, ok := in.ToolWrite()
	if !ok {
		return unreadable
	}
	next, ok := applyWrite(string(raw), write)
	if !ok {
		return unreadable
	}
	var before, after settingsDoc
	if len(raw) > 0 && json.Unmarshal(raw, &before) != nil {
		return unreadable
	}
	if json.Unmarshal([]byte(next), &after) != nil {
		return unreadable
	}
	for _, row := range after.Permissions.Deny {
		if !slices.Contains(before.Permissions.Deny, row) {
			return "permissions.deny: " + row
		}
	}
	held := append(slices.Clone(before.Permissions.Deny), before.Permissions.Ask...)
	for _, row := range after.Permissions.Ask { // a row moved from deny to ask loosens, so it is not an addition
		if !slices.Contains(held, row) {
			return "permissions.ask: " + row
		}
	}
	return ""
}

// applyWrite is the file's text after the write; ok is false when a replacement's old text is not in the file.
func applyWrite(text string, w event.ToolWrite) (string, bool) {
	if w.Whole {
		return w.Content, true
	}
	for _, edit := range w.Edits {
		if !strings.Contains(text, edit.Old) {
			return "", false
		}
		n := 1
		if edit.All {
			n = -1
		}
		text = strings.Replace(text, edit.Old, edit.New, n)
	}
	return text, true
}
