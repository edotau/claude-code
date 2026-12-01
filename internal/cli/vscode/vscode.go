// Package vscode merges the harness settings and keybindings templates into VS Code.
package vscode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/theme"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// lockWait bounds the wait for a sibling invocation; past the budget the merge errors rather than hang.
const lockWait = 5 * time.Second

// beforeWrite is a test seam that runs inside the lock just before the staleness re-check.
var beforeWrite func(dest string)

// mergeResult is what one merge attempt produced.
type mergeResult struct {
	Changed bool
	Backup  string
}

// syncSettings renders template with __CLAUDE_HOME__/__CLAUDE_BIN__ expanded and merges it into dest.
func syncSettings(template, dest, claudeHome, claudeBin string, check bool) (mergeResult, error) {
	rawTemplate := assets.VSCodeMachineSettingsTemplate()
	if template != "" {
		b, err := os.ReadFile(template)
		if err != nil {
			return mergeResult{}, err
		}
		rawTemplate = b
	}
	rendered := strings.ReplaceAll(string(rawTemplate), "__CLAUDE_HOME__", jsonEscape(claudeHome))
	// terminal profiles run "exec __CLAUDE_BIN__/…" through bash -lic, so there the path is shell-quoted
	rendered = strings.ReplaceAll(rendered, "exec __CLAUDE_BIN__/", "exec "+jsonEscape(shellBin(claudeBin))+"/")
	rendered = strings.ReplaceAll(rendered, "__CLAUDE_BIN__", jsonEscape(claudeBin))
	var overlay map[string]any
	if err := json.Unmarshal(textutil.StripJSONC([]byte(rendered)), &overlay); err != nil {
		return mergeResult{}, fmt.Errorf("template: %w", err)
	}
	overlay = dropMissingGoPin(overlay)

	// Read, backup and write are one critical section; the lock lives in harness state, not beside VS Code's file.
	var result mergeResult
	err := withLock("vscode.lock", dest, check, func() (mergeErr error) {
		result, mergeErr = merge(dest, overlay, check)
		return mergeErr
	})
	return result, err
}

// shellBin quotes claudeBin for sh, as "$HOME"/… when under home so profiles copy between machines.
func shellBin(claudeBin string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return textutil.QuoteSH(claudeBin)
	}
	if rel, ok := strings.CutPrefix(claudeBin, home+string(filepath.Separator)); ok {
		return `"$HOME"/` + textutil.QuoteSH(rel)
	}
	return textutil.QuoteSH(claudeBin)
}

// withLock runs fn under the named harness-state lock (check runs it unlocked: --check/--dry-run drop no lock file).
func withLock(name, dest string, check bool, fn func() error) error {
	if check {
		return fn()
	}
	lock := filepath.Join(paths.StateDir(), name)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return err
	}
	ran, err := paths.TryFileLock(lock, lockWait, fn)
	if !ran && err != nil {
		return fmt.Errorf("vscode: lock %s: %w", lock, err)
	}
	if !ran {
		return fmt.Errorf("vscode: could not acquire a lock on %s within %s", dest, lockWait)
	}
	return err
}

func merge(dest string, overlay map[string]any, check bool) (mergeResult, error) {
	base := map[string]any{}
	rawBase, err := readBase(dest, "settings", &base)
	if err != nil {
		return mergeResult{}, err
	}
	merged := theme.DeepMerge(base, keepUserWrapper(base, overlay))
	if reflect.DeepEqual(base, merged) {
		return mergeResult{}, nil
	}
	if check {
		return mergeResult{Changed: true}, nil
	}
	body, err := marshalJSONC(merged, retainedComments(rawBase))
	if err != nil {
		return mergeResult{}, err
	}
	return writeGuarded(dest, "settings", rawBase, body)
}

const wrapperKey = "claudeCode.claudeProcessWrapper"

// keepUserWrapper returns overlay without the process wrapper when base sets a different one (the user's own).
func keepUserWrapper(base, overlay map[string]any) map[string]any {
	cur, _ := base[wrapperKey].(string)
	if cur == "" || cur == overlay[wrapperKey] {
		return overlay
	}
	out := maps.Clone(overlay)
	delete(out, wrapperKey)
	return out
}

// goPinKey pins the Go extension's go binary; the template's ~/.local/go exists only where make installed it.
const goPinKey = "go.alternateTools"

// dropMissingGoPin returns overlay without the go.alternateTools "go" pin when that binary is not on disk.
func dropMissingGoPin(overlay map[string]any) map[string]any {
	tools, _ := overlay[goPinKey].(map[string]any)
	pin, _ := tools["go"].(string)
	if pin == "" {
		return overlay
	}
	if _, err := os.Stat(paths.ExpandHome(pin)); err == nil {
		return overlay
	}
	out, rest := maps.Clone(overlay), maps.Clone(tools)
	delete(rest, "go")
	delete(out, goPinKey)
	if len(rest) > 0 {
		out[goPinKey] = rest
	}
	return out
}

// jsonEscape returns s escaped for use inside a JSON string literal (a path may hold quotes or backslashes).
func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return string(b[1 : len(b)-1])
}

// readBase loads dest's JSONC into into (a missing, blank or comment-only file leaves it) and returns the raw bytes.
func readBase(dest, label string, into any) ([]byte, error) {
	rawBase, err := os.ReadFile(dest)
	switch {
	case err == nil:
		if stripped := textutil.StripJSONC(rawBase); len(bytes.TrimSpace(stripped)) > 0 {
			if err := json.Unmarshal(stripped, into); err != nil {
				return nil, fmt.Errorf("live %s: %w", label, err)
			}
		}
	case !os.IsNotExist(err):
		return nil, err
	}
	return rawBase, nil
}

// writeGuarded backs dest up and atomically replaces it with body, but only while rawBase is still on disk.
func writeGuarded(dest, label string, rawBase, body []byte) (mergeResult, error) {
	dest, err := paths.ResolveLink(dest, false)
	if err != nil {
		return mergeResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return mergeResult{}, err
	}
	if beforeWrite != nil {
		beforeWrite(dest)
	}
	// VS Code takes no lock of ours: write only while the merged bytes are still on disk (missing reads as nil).
	backup, err := paths.WriteIfUnchanged(dest, rawBase, body, 0o600, label)
	if err != nil {
		return mergeResult{Backup: backup}, err
	}
	return mergeResult{Changed: true, Backup: backup}, nil
}

// syncOptions are `configure vscode`'s paths; an empty field resolves to the platform default.
type syncOptions struct {
	Template, Dest, ExtensionsDir, KeybindingsTemplate, KeybindingsDest string
	Check                                                               bool // never write (--check and --dry-run)
}

// outcome is one sync run's results: settings template, keybindings and extension link.
type outcome struct {
	DestPath   string
	Result     mergeResult
	KbDestPath string
	Skip       bool // keybindings were not synced; Note says why
	Note       string
	KbResult   mergeResult
	ExtResults []extensionResult
	ExtNote    string // why the extensions were not linked (no source folder, or a Windows link failure)
}

// syncAll merges the settings and keybindings templates (the latter unless no local client), then links the extension.
func syncAll(o syncOptions) (outcome, error) {
	out := outcome{DestPath: o.Dest}
	if o.Dest == "" {
		p, err := paths.VSCodeSettings()
		if err != nil {
			return out, err
		}
		out.DestPath = p
	}
	var err error
	if out.Result, err = syncSettings(o.Template, out.DestPath, paths.ConfigDir(), paths.BinDir(), o.Check); err != nil {
		return out, err
	}
	if out.KbDestPath, out.Skip, out.Note, err = resolveDest(o.KeybindingsDest, o.Dest); err != nil {
		return out, err
	}
	if !out.Skip {
		if out.KbResult, err = syncKeybindings(o.KeybindingsTemplate, out.KbDestPath, o.Check); err != nil {
			return out, err
		}
	}
	err = syncExtension(&out, o)
	return out, err
}

// syncExtension links every extension folder into o's extensions dir; a missing source folder is noted, not an error.
func syncExtension(out *outcome, o syncOptions) error {
	home := paths.ConfigDir()
	sources, err := extensionSources(home)
	if errors.Is(err, fs.ErrNotExist) {
		out.ExtNote = "source " + extensionsRoot(home) + " not found"
		return nil
	}
	if err != nil {
		return err
	}
	dir := o.ExtensionsDir
	if dir == "" {
		if dir, err = defaultExtensionsDir(); err != nil {
			return err
		}
	}
	for _, source := range sources {
		res, err := linkExtension(source, dir, o.Check)
		if err != nil && runtime.GOOS == "windows" {
			out.ExtNote = "link failed (Windows symlinks need Developer Mode): " + err.Error()
			return nil
		}
		if err != nil {
			return err
		}
		out.ExtResults = append(out.ExtResults, res)
	}
	return nil
}

// resolveDest places keybindings.json: explicit wins, then the explicit settings dest's directory, else the User dir.
func resolveDest(explicit, dest string) (path string, skip bool, note string, err error) {
	switch {
	case explicit != "":
		return explicit, false, "", nil
	case dest != "":
		return filepath.Join(filepath.Dir(dest), "keybindings.json"), false, "", nil
	}
	return defaultKeybindingsDest()
}

// ChatKeybinding is the VS Code keybinding entry for goos (runtime.GOOS when "") that launches `agents msg --tui`.
func ChatKeybinding(goos string) map[string]any {
	if goos == "" {
		goos = runtime.GOOS
	}
	entries := forPlatform([]map[string]any{{
		"key":     "ctrl+shift+m",
		"mac":     "cmd+shift+m",
		"command": "workbench.action.terminal.sendSequence",
		"args":    map[string]any{"text": "claude-code agents msg --tui\r"},
		"when":    "terminalFocus",
	}}, goos)
	return entries[0]
}

// ChatKeybindingJSON returns the indented JSON keybinding entry for opening the Agent Chat TUI in VS Code.
func ChatKeybindingJSON(goos string) ([]byte, error) {
	return marshalJSONC(ChatKeybinding(goos), "")
}

// skipToken is the index past the string or comment starting at b[i] (a line comment stops at its newline), else i.
func skipToken(b []byte, i int) int {
	switch {
	case b[i] == '"':
		for i++; i < len(b) && b[i] != '"'; i++ {
			if b[i] == '\\' {
				i++
			}
		}
		return min(i+1, len(b))
	case bytes.HasPrefix(b[i:], []byte("//")):
		if n := bytes.IndexByte(b[i:], '\n'); n >= 0 {
			return i + n
		}
		return len(b)
	case bytes.HasPrefix(b[i:], []byte("/*")):
		if n := bytes.Index(b[i+2:], []byte("*/")); n >= 0 {
			return i + n + 4
		}
		return len(b)
	}
	return i
}
