package configure

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// ThemeKind says how a source reaches its target: keys merged, settings lines merged, or the file copied.
type ThemeKind string

const (
	ThemeKeys  ThemeKind = "keys"
	ThemeFile  ThemeKind = "file"
	ThemeLines ThemeKind = "lines" // "key = value" settings merged into the owner's file, other lines kept
)

// Theme edit actions; skip carries a reason and is never written.
const (
	ThemeAdd    = "add"
	ThemeChange = "change"
	ThemeKeep   = "keep"
	ThemeSkip   = "skip"
)

const noStatuslineConfig = "no statusline style config in the rebuild yet"

// statuslineReadInPlace: platform/ansi reads the gradient key from the theme directory itself, so nothing is copied.
const statuslineReadInPlace = "read in place from the config directory's theme/: its gradient key colours claude-code output"

// ThemeTarget is one theme source and the tool file it belongs in; Path is empty when the tool has no known file.
type ThemeTarget struct {
	Source string // path under the theme directory
	Tool   string
	Path   string
	Kind   ThemeKind
	Skip   string // fixed reason this source has no target
}

// ThemeEdit is one planned change: one key for ThemeKeys sources, the whole file (empty Key) for ThemeFile.
type ThemeEdit struct {
	Tool   string    `json:"tool"`
	Source string    `json:"source"`
	Target string    `json:"target"`
	Kind   ThemeKind `json:"kind"`
	Key    string    `json:"key,omitempty"`
	Action string    `json:"action"`
	Reason string    `json:"reason,omitempty"`
	value  any       // the key's value, or the source bytes for a whole file
}

// ThemeBackup records one rewritten target; Existed is false when apply created it, so revert removes it.
type ThemeBackup struct {
	Target  string      `json:"target"`
	Backup  string      `json:"backup,omitempty"`
	Existed bool        `json:"existed"`
	Mode    os.FileMode `json:"mode"`
}

type ThemeResult struct {
	Backups []ThemeBackup `json:"backups"`
}

// DefaultThemeResolver maps a tool name to its file (opencode-themes: its directory) from the vendor path helpers.
func DefaultThemeResolver(tool string) string {
	switch tool {
	case "copilot":
		return filepath.Join(paths.CopilotHome(), "settings.json")
	case "gemini":
		return filepath.Join(paths.GeminiDir(), "settings.json")
	case "opencode":
		return filepath.Join(paths.OpencodeConfigDir(), "tui.json")
	case "opencode-themes":
		return filepath.Join(paths.OpencodeConfigDir(), "themes")
	case "ghostty":
		return ghosttyConfig()
	}
	return ""
}

// ghosttyConfig follows ghostty's own lookup: $XDG_CONFIG_HOME, else ~/.config.
func ghosttyConfig() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "ghostty", "config")
}

// ThemeTargets builds the source-to-target table; resolve returns "" for a tool it cannot place.
func ThemeTargets(dir string, resolve func(tool string) string) ([]ThemeTarget, error) {
	rows := []ThemeTarget{
		{Source: "statusline.json", Tool: "statusline", Kind: ThemeKeys, Skip: statuslineReadInPlace},
		{Source: "palette.json", Tool: "statusline", Kind: ThemeKeys, Skip: noStatuslineConfig},
		{Source: "opencode.json", Tool: "opencode", Path: resolve("opencode"), Kind: ThemeKeys},
		{Source: "copilot.json", Tool: "copilot", Path: resolve("copilot"), Kind: ThemeKeys},
		{Source: "gemini.json", Tool: "gemini", Path: resolve("gemini"), Kind: ThemeKeys},
		{Source: "ghostty.conf", Tool: "ghostty", Path: resolve("ghostty"), Kind: ThemeLines},
	}
	files, err := filepath.Glob(filepath.Join(dir, "opencode-themes", "*.json"))
	if err != nil {
		return nil, fmt.Errorf("configure: theme glob: %w", err)
	}
	themes := resolve("opencode-themes")
	for _, file := range files {
		row := ThemeTarget{Source: filepath.Join("opencode-themes", filepath.Base(file)), Tool: "opencode-themes",
			Kind: ThemeFile}
		if themes != "" {
			row.Path = filepath.Join(themes, filepath.Base(file))
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// ThemePlan reads sources and targets only; each edit is add, change, keep or skip with a reason.
func ThemePlan(dir string, targets []ThemeTarget) ([]ThemeEdit, error) {
	var edits []ThemeEdit
	for _, target := range targets {
		got, err := planTarget(dir, target)
		if err != nil {
			return nil, err
		}
		edits = append(edits, got...)
	}
	return edits, nil
}

func planTarget(dir string, t ThemeTarget) ([]ThemeEdit, error) {
	base := ThemeEdit{Tool: t.Tool, Source: t.Source, Target: t.Path, Kind: t.Kind}
	switch {
	case t.Skip != "":
		return []ThemeEdit{skipped(base, t.Skip)}, nil
	case t.Path == "":
		return []ThemeEdit{skipped(base, "no config file known for "+t.Tool)}, nil
	}
	src, err := os.ReadFile(filepath.Join(dir, t.Source))
	if errors.Is(err, os.ErrNotExist) {
		return []ThemeEdit{skipped(base, "source file absent")}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("configure: read theme source: %w", err)
	}
	have, err := os.ReadFile(t.Path)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return nil, fmt.Errorf("configure: read theme target: %w", err)
	}
	switch t.Kind {
	case ThemeFile:
		// A theme file may add its own folder, but only inside a config directory the tool already made.
		if _, err := os.Stat(filepath.Dir(filepath.Dir(t.Path))); err != nil {
			return []ThemeEdit{skipped(base, "target directory missing")}, nil
		}
		return []ThemeEdit{planFile(base, src, src, have, missing)}, nil
	case ThemeLines:
		if _, err := os.Stat(filepath.Dir(t.Path)); err != nil {
			return []ThemeEdit{skipped(base, "target directory missing")}, nil
		}
		return []ThemeEdit{planFile(base, src, mergeLines(have, src), have, missing)}, nil
	}
	return planKeys(base, src, have, missing)
}

func skipped(e ThemeEdit, reason string) ThemeEdit {
	e.Action, e.Reason = ThemeSkip, reason
	return e
}

// planFile compares want, the content the target should hold, with what it holds; the edit carries the source.
func planFile(e ThemeEdit, src, want, have []byte, missing bool) ThemeEdit {
	e.value = src
	switch {
	case missing:
		e.Action = ThemeAdd
	case bytes.Equal(want, have):
		e.Action = ThemeKeep
	default:
		e.Action = ThemeChange
	}
	return e
}

// mergeLines puts src's settings into have: a key's lines replace its old ones in place and new keys append.
func mergeLines(have, src []byte) []byte {
	if len(bytes.TrimSpace(have)) == 0 {
		return src
	}
	var order []string
	lines := map[string][]string{}
	for _, line := range strings.Split(strings.TrimRight(string(src), "\n"), "\n") {
		key := lineKey(line)
		if key == "" {
			continue
		}
		if _, seen := lines[key]; !seen {
			order = append(order, key)
		}
		lines[key] = append(lines[key], line)
	}
	var out []string
	placed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(string(have), "\n"), "\n") {
		key := lineKey(line)
		switch themed, ok := lines[key]; {
		case !ok:
			out = append(out, line)
		case !placed[key]:
			out, placed[key] = append(out, themed...), true
		}
	}
	for _, key := range order {
		if !placed[key] {
			out = append(out, lines[key]...)
		}
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

// lineKey is the setting a "key = value" line names; "" for a comment, a blank or a line with no "=".
func lineKey(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return ""
	}
	key, _, ok := strings.Cut(trimmed, "=")
	if !ok {
		return ""
	}
	return strings.TrimSpace(key)
}

func planKeys(e ThemeEdit, src, have []byte, missing bool) ([]ThemeEdit, error) {
	if missing {
		if _, err := os.Stat(filepath.Dir(e.Target)); err != nil {
			return []ThemeEdit{skipped(e, "target directory missing")}, nil
		}
	}
	want, err := vendorcfg.ParseTree(vendorcfg.FormatJSONC, src)
	if err != nil {
		return nil, fmt.Errorf("configure: theme source %s: %w", e.Source, err)
	}
	current, err := vendorcfg.ParseTree(vendorcfg.FormatJSONC, have)
	if err != nil {
		return []ThemeEdit{skipped(e, "target is not valid JSON")}, nil
	}
	keys := make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]ThemeEdit, 0, len(keys))
	for _, key := range keys {
		edit := e
		edit.Key, edit.value = key, want[key]
		old, ok := current[key]
		switch {
		case !ok:
			edit.Action = ThemeAdd
		case sameValue(old, want[key]):
			edit.Action = ThemeKeep
		default:
			edit.Action = ThemeChange
		}
		out = append(out, edit)
	}
	return out, nil
}

// sameValue compares decoded values by canonical JSON so number spellings and map order do not differ.
func sameValue(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// ThemeApply writes add and change edits after backing each target up under backupsDir; a partial result is returned.
func ThemeApply(plan []ThemeEdit, backupsDir string) (ThemeResult, error) {
	var result ThemeResult
	var order []string
	groups := map[string][]ThemeEdit{}
	for _, e := range plan {
		if e.Action != ThemeAdd && e.Action != ThemeChange {
			continue
		}
		if _, seen := groups[e.Target]; !seen {
			order = append(order, e.Target)
		}
		groups[e.Target] = append(groups[e.Target], e)
	}
	for _, target := range order {
		backup, err := applyTarget(groups[target], backupsDir, len(result.Backups))
		if err != nil {
			return result, err
		}
		result.Backups = append(result.Backups, backup)
	}
	return result, nil
}

func applyTarget(edits []ThemeEdit, backupsDir string, n int) (ThemeBackup, error) {
	target := edits[0].Target
	mode := os.FileMode(0o600)
	if edits[0].Kind != ThemeKeys {
		mode = 0o644
	}
	backup := ThemeBackup{Target: target, Mode: mode}
	have, err := os.ReadFile(target)
	switch {
	case err == nil:
		info, statErr := os.Stat(target)
		if statErr != nil {
			return backup, statErr
		}
		backup.Existed, backup.Mode = true, info.Mode().Perm()
		if target, err = filepath.EvalSymlinks(target); err != nil {
			return backup, fmt.Errorf("configure: resolve theme target: %w", err)
		}
		backup.Target = target
		if backup.Backup, err = saveThemeBackup(backupsDir, n, target, have); err != nil {
			return backup, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return backup, fmt.Errorf("configure: read theme target: %w", err)
	}
	next, err := themeBytes(edits, have)
	if err != nil {
		return backup, err
	}
	return backup, fsx.WriteAtomic(target, next, backup.Mode)
}

// themeBytes is the target's new content: the source file, or the existing document with each key spliced in.
func themeBytes(edits []ThemeEdit, have []byte) ([]byte, error) {
	if kind := edits[0].Kind; kind == ThemeFile || kind == ThemeLines {
		src, ok := edits[0].value.([]byte)
		if !ok {
			return nil, errors.New("configure: theme edit carries no file bytes")
		}
		if kind == ThemeLines {
			return mergeLines(have, src), nil
		}
		return src, nil
	}
	doc := have
	if len(bytes.TrimSpace(vendorcfg.StripJSONC(doc))) == 0 {
		doc = []byte("{}\n")
	}
	for _, e := range edits {
		var err error
		if doc, err = vendorcfg.SpliceJSON(doc, []string{e.Key}, e.value); err != nil {
			return nil, fmt.Errorf("configure: set %s in %s: %w", e.Key, e.Tool, err)
		}
	}
	return doc, nil
}

func saveThemeBackup(dir string, n int, target string, data []byte) (string, error) {
	if dir == "" {
		return "", errors.New("configure: a backups directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "theme-"+strconv.Itoa(os.Getpid())+"-"+strconv.Itoa(n)+"-"+filepath.Base(target)+".bak")
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("configure: backup %s exists", path)
	}
	return path, fsx.WriteAtomic(path, data, 0o600)
}

// ThemeRevert restores each backed-up target and removes each target that apply created.
func ThemeRevert(result ThemeResult) error {
	var errs []error
	for i := len(result.Backups) - 1; i >= 0; i-- {
		b := result.Backups[i]
		if !b.Existed {
			if err := os.Remove(b.Target); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		data, err := os.ReadFile(b.Backup)
		if err == nil {
			err = fsx.WriteAtomic(b.Target, data, b.Mode)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("configure: revert %s: %w", b.Target, err))
		}
	}
	return errors.Join(errs...)
}
