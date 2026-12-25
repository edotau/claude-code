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

// compiledList is the deny list built into .hookd.
const compiledList = "**/internal/assets/settings/deny.json"

// guardCheck asks when a write adds a deny or ask to a policy file; removing one, allowing more and code edits pass.
func (s *source) guardCheck(in event.HookInput, c call) (event.PermissionVerdict, string) {
	if c.kind != kindWrite {
		return "", ""
	}
	settings := filepath.Join(s.configDir, "settings.json")
	for _, p := range c.paths {
		if !samePath(p, settings) && !layers.MatchGlob(seedTemplate, p) && !layers.MatchGlob(compiledList, p) {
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

// policyDoc is a policy file of either shape: settings.json's permissions, or the compiled list's entries.
type policyDoc struct {
	settingsDoc
	Entries []Entry `json:"deny"`
}

// restriction is one row or built-in check that denies or asks.
type restriction struct {
	verdict event.PermissionVerdict
	rule    string
}

// restrictions lists every deny and ask in the file, in file order with denies first for settings.json.
func (d policyDoc) restrictions() []restriction {
	var out []restriction
	for _, row := range d.Permissions.Deny {
		out = append(out, restriction{event.VerdictDeny, row})
	}
	for _, row := range d.Permissions.Ask {
		out = append(out, restriction{event.VerdictAsk, row})
	}
	for _, e := range d.Entries {
		for _, row := range e.Rows {
			out = append(out, restriction{event.PermissionVerdict(e.Verdict), row})
		}
		if e.Check != "" {
			out = append(out, restriction{event.PermissionVerdict(e.Verdict), "check " + e.Check})
		}
	}
	return out
}

// addedRestriction names the first deny or ask the write adds to the policy file at path; "" when it adds none.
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
	var before, after policyDoc
	if len(raw) > 0 && json.Unmarshal(raw, &before) != nil {
		return unreadable
	}
	if json.Unmarshal([]byte(next), &after) != nil {
		return unreadable
	}
	held := before.restrictions()
	for _, r := range after.restrictions() {
		if !slices.ContainsFunc(held, func(h restriction) bool {
			return h.rule == r.rule && (h.verdict == r.verdict || h.verdict == event.VerdictDeny)
		}) {
			return string(r.verdict) + ": " + r.rule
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
