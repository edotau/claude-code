package configure

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/desktop"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/vscode"
)

// GuidedArgs makes a menu pick of revert a preview: the menu takes no flags, and a revert overwrites files.
func GuidedArgs(page string) []string {
	if page == "revert" {
		return []string{"--dry-run"}
	}
	return nil
}

// ScratchCopy lets --check run the real formatter on a throwaway copy, so the settings file is never written.
func ScratchCopy(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("existing settings: %w", err)
	}
	file, err := os.CreateTemp("", "settings-check-*.json")
	if err != nil {
		return "", err
	}
	_, err = file.Write(raw)
	if err = errors.Join(err, file.Close()); err != nil {
		return "", errors.Join(err, os.Remove(file.Name()))
	}
	return file.Name(), nil
}

type diffLine struct {
	Op   string `json:"op"`
	Text string `json:"text"`
}

type HistoryDiff struct {
	Snapshot string     `json:"snapshot"`
	Path     string     `json:"path"`
	Changed  bool       `json:"changed"`
	Lines    []diffLine `json:"lines"`
}

func DiffLatestSnapshot(store *vault.Store, path string) (HistoryDiff, error) {
	ids, err := store.ListSettingsBackups()
	if err != nil {
		return HistoryDiff{}, err
	}
	if len(ids) == 0 {
		return HistoryDiff{}, errors.New("no settings snapshots (run 'claude-code configure history --snapshot')")
	}
	latest := ids[len(ids)-1]
	before, err := store.GetSettingsBackup(latest)
	if err != nil {
		return HistoryDiff{}, err
	}
	after, err := os.ReadFile(path)
	if err != nil {
		return HistoryDiff{}, fmt.Errorf("existing settings: %w", err)
	}
	lines := lineDiff(splitLines(before), splitLines(after))
	return HistoryDiff{Snapshot: latest, Path: path, Changed: !bytes.Equal(before, after), Lines: lines}, nil
}

// splitLines drops the final newline first so a file's last line is not followed by an empty one.
func splitLines(raw []byte) []string {
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

// lineDiff lists the lines only in a ("-") or only in b ("+"), in file order, from a longest-common-subsequence table.
func lineDiff(a, b []string) []diffLine {
	lcs := lcsTable(a, b)
	out := []diffLine{}
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			i, j = i+1, j+1
		case j == len(b) || (i < len(a) && lcs[i+1][j] >= lcs[i][j+1]):
			out = append(out, diffLine{Op: "-", Text: a[i]})
			i++
		default:
			out = append(out, diffLine{Op: "+", Text: b[j]})
			j++
		}
	}
	return out
}

// lcsTable[i][j] is the longest-common-subsequence length of a[i:] and b[j:].
func lcsTable(a, b []string) [][]int {
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i, line := range slices.Backward(a) {
		for j := len(b) - 1; j >= 0; j-- {
			if line == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	return lcs
}

func FormatHistoryDiff(w io.Writer, d HistoryDiff) {
	theme := ansi.ThemeFor(w)
	fmt.Fprintf(w, "snapshot: %s  changed: %t\n", d.Snapshot, d.Changed)
	for _, line := range d.Lines {
		text := textx.Truncate(line.Op+" "+line.Text, 80)
		if line.Op == "-" {
			text = theme.Err(text)
		} else {
			text = theme.OK(text)
		}
		fmt.Fprintln(w, text)
	}
}

// RevertRecord is what the latest theme or editor apply saved in the vault cache so it can be undone later.
type RevertRecord struct {
	Kind   string          `json:"kind"`
	At     time.Time       `json:"at"`
	Theme  *ThemeResult    `json:"theme,omitempty"`
	VSCode []vscode.Backup `json:"vscode,omitempty"`
}

func (r RevertRecord) Targets() []string {
	var out []string
	if r.Theme != nil {
		for _, b := range r.Theme.Backups {
			out = append(out, b.Target)
		}
	}
	for _, b := range r.VSCode {
		out = append(out, b.Target)
	}
	return out
}

func (r RevertRecord) Restore() error {
	var errs []error
	if r.Theme != nil {
		errs = append(errs, ThemeRevert(*r.Theme))
	}
	for _, b := range r.VSCode {
		errs = append(errs, vscode.Revert(b))
	}
	return errors.Join(errs...)
}

const (
	RevertCachePrefix = "configure-revert-"
	RevertTheme       = "theme"
	RevertVSCode      = "vscode"
	RevertSettings    = "settings"
)

// LatestRevert returns the newest stored record among kinds.
func LatestRevert(store *vault.Store, kinds []string) (RevertRecord, bool, error) {
	var latest RevertRecord
	found := false
	for _, kind := range kinds {
		raw, ok, err := store.GetCache(RevertCachePrefix + kind)
		if err != nil {
			return latest, false, err
		}
		if !ok {
			continue
		}
		var rec RevertRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return latest, false, fmt.Errorf("revert record %s: %w", kind, err)
		}
		if !found || rec.At.After(latest.At) {
			latest, found = rec, true
		}
	}
	return latest, found, nil
}

type RevertReport struct {
	Kind    string         `json:"kind"`
	ID      string         `json:"id"`
	Targets []string       `json:"targets"`
	DryRun  bool           `json:"dry_run"`
	Applied bool           `json:"applied"`
	Restore *RestoreResult `json:"restore,omitempty"`
}

func FormatRevertText(w io.Writer, r RevertReport) {
	did := "reverted"
	if r.DryRun {
		did = "would revert"
	}
	fmt.Fprintf(w, "%s: %s  from: %s\n", did, r.Kind, r.ID)
	for _, target := range r.Targets {
		fmt.Fprintln(w, textx.Truncate("  "+target, 80))
	}
	if r.DryRun {
		fmt.Fprintln(w, "dry run: nothing written (run 'claude-code configure revert' to apply)")
	}
	if r.Restore != nil {
		fmt.Fprintf(w, "changed: %t  previous saved as: %s\n", r.Restore.Changed, r.Restore.Previous.ID)
	}
}

// VSCodeTarget is one located settings file and, with --picker-key, the edits planned or written for it.
type VSCodeTarget struct {
	Edition  string         `json:"edition"`
	Path     string         `json:"path"`
	Exists   bool           `json:"exists"`
	Edits    []vscode.Edit  `json:"edits,omitempty"`
	Applied  bool           `json:"applied"`
	Backup   string         `json:"backup,omitempty"`
	Error    string         `json:"error,omitempty"`
	Snapshot *vscode.Backup `json:"-"`
}

func PlanVSCode(loc vscode.Location, desired *vscode.Desired, apply bool) VSCodeTarget {
	t := VSCodeTarget{Edition: string(loc.Edition), Path: loc.SettingsPath, Exists: loc.Exists}
	if desired == nil || !loc.Exists {
		return t
	}
	plan, err := vscode.Plan(loc.SettingsPath, *desired)
	if err != nil {
		t.Error = err.Error()
		return t
	}
	t.Edits = plan.Edits()
	if !apply {
		return t
	}
	applied, err := vscode.Apply(plan, vscode.ApplyOptions{})
	if err != nil {
		t.Error = err.Error()
		return t
	}
	t.Applied, t.Edits = true, applied.Changed
	if applied.Backup != nil {
		t.Backup, t.Snapshot = applied.Backup.Path, applied.Backup
	}
	return t
}

func FormatVSCodeText(w io.Writer, targets []VSCodeTarget, ext *vscode.ExtensionResult, health []vscode.ExtensionHealth, extErr error) {
	for _, t := range targets {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("%-16s exists=%-5t %s", t.Edition, t.Exists, t.Path), 80))
		for _, e := range t.Edits {
			fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("  %-7s %s  (%d bytes)", e.Action, e.Key, len(e.NewValue)), 80))
		}
		if t.Applied {
			fmt.Fprintln(w, textx.Truncate("  written; backup: "+t.Backup, 80))
		}
		if t.Error != "" {
			fmt.Fprintln(w, textx.Truncate("  error: "+t.Error, 80))
		}
	}
	if ext != nil {
		fmt.Fprintf(w, "extension %-36s profiles=%d stage=%s\n", ext.ID, len(ext.Profiles), ext.StageDir)
		for _, p := range ext.Profiles {
			label := ext.Labels[p]
			if label == "" {
				label = vscode.ProfileTabLabel(p)
			}
			fmt.Fprintf(w, "  tab: %s\n", label)
		}
		for _, link := range ext.Linked {
			fmt.Fprintf(w, "  linked: %s\n", link)
		}
	}
	formatVSCodeHealth(w, health)
	if extErr != nil {
		fmt.Fprintf(w, "  extension error: %v\n", extErr)
	}
}

func formatVSCodeHealth(w io.Writer, health []vscode.ExtensionHealth) {
	for _, h := range health {
		status := "healthy"
		switch {
		case h.Repaired:
			status = "repaired"
		case !h.Healthy():
			status = strings.Join(vscodeIssues(h), ", ") + " (run --apply to repair)"
		}
		fmt.Fprintf(w, "  registration %-36s %s  %s\n", h.ID, status, h.ExtensionsDir)
	}
}

func vscodeIssues(h vscode.ExtensionHealth) []string {
	var out []string
	if !h.Linked {
		out = append(out, "unlinked")
	}
	if h.Obsolete {
		out = append(out, "obsolete")
	}
	if !h.InExtensionsJSON {
		out = append(out, "missing from extensions.json")
	}
	return out
}

type DesktopReport struct {
	Location desktop.Location `json:"location"`
	Servers  []desktop.Server `json:"servers"`
}

type ThemeReport struct {
	Dir     string        `json:"dir"`
	Applied bool          `json:"applied"`
	Edits   []ThemeEdit   `json:"edits"`
	Backups []ThemeBackup `json:"backups,omitempty"`
}

func FormatThemeText(w io.Writer, report ThemeReport) {
	for _, e := range report.Edits {
		label := e.Source
		if e.Key != "" {
			label = e.Source + ":" + e.Key
		}
		line := fmt.Sprintf("%-7s %-14s %s", e.Action, e.Tool, label)
		if e.Reason != "" {
			line += "  (" + e.Reason + ")"
		}
		fmt.Fprintln(w, textx.Truncate(line, 80))
	}
	if report.Applied {
		fmt.Fprintf(w, "applied (%d backup(s))\n", len(report.Backups))
	}
}
