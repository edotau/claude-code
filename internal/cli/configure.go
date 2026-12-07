package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/menu"
	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/ops/desktop"
	"github.com/edotau/claude-code/internal/ops/vscode"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/vault"
)

// NewConfigureVerb returns the top-level "configure" verb: guided setup pages over settings, routing and editors.
func NewConfigureVerb() Verb {
	return Verb{
		Name:    "configure",
		Summary: "guided setup: providers, routing, theme, editors, settings backups",
		Run:     runConfigure,
	}
}

var configureValueFlags = []string{"path", "out", "format", "picker-key", "vault", "dir", "agent", "profile", "root"}

// configureSpec is a function, not a variable: the handlers print usage, which reads this list.
func configureSpec() subVerbSpec {
	return subVerbSpec{
		name:       "configure",
		synopsis:   []string{"[<page>] [flags]", "<page> -h"},
		valueFlags: configureValueFlags,
		commands: []command{
			{name: "desktop", group: "EDITORS", summary: "list Claude Desktop MCP servers, or set its gateway profile", run: runConfigureDesktop},
			{name: "theme", group: "EDITORS", summary: "plan, apply or revert theme files", run: runConfigureTheme},
			{name: "vscode", group: "EDITORS", summary: "locate VS Code settings; plan or write the picker", run: runConfigureVSCode},
			{name: "agents", group: "ROUTING", args: "[<agent> k=v...]", summary: "show or set per-agent routing and model pins", run: runConfigureAgents},
			{name: "databricks", group: "ROUTING", summary: "Databricks profiles and sign-in state", run: runConfigureDatabricks},
			{name: "models", group: "ROUTING", summary: "list pinned models and the model catalog", run: runConfigureModels},
			{name: "provider", group: "ROUTING", args: "[<profile>] [<name> provider=<p> k=v...]", summary: "list or edit provider and profile rows", run: runConfigureProvider},
			{name: "remote", group: "ROUTING", summary: "tailnet machines and ssh reachability (read-only)", run: runConfigureRemote},
			{name: "routing", group: "ROUTING", args: "[<key>=<value>...]", summary: "show or set routing pool, pins and tiers", run: runConfigureRouting},
			{name: "backup", group: "SETTINGS", summary: "snapshot settings.json into the vault", run: runConfigureBackup},
			{name: "fmt", group: "SETTINGS", summary: "reformat settings.json (whitespace only)", run: runConfigureFmt},
			{name: "history", group: "SETTINGS", summary: "save, list or diff settings snapshots", run: runConfigureHistory},
			{name: "restore", group: "SETTINGS", args: "[<id>]", summary: "list snapshots, or restore one", run: runConfigureRestore},
			{name: "revert", group: "SETTINGS", summary: "undo the latest theme/editor apply, else restore a snapshot", run: runConfigureRevert},
			{name: "show", group: "SETTINGS", summary: "list stored vault overlays and their sizes", run: runConfigureShow},
		},
		notes:    []string{"Bare on a terminal opens the guided page menu."},
		fallback: runConfigureGuided,
	}
}

func runConfigure(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, configureSpec())
}

// runConfigureGuided opens the page menu on a terminal; without one (or with stray flags) it prints the help.
func runConfigureGuided(ctx context.Context, args []string, streams IO) int {
	if len(args) > 0 || !ansi.IsTTY(streams.Out) {
		paintUsage(streams.Out, configureSpec().help)
		return ExitOK
	}
	spec := configureSpec()
	chosen, err := menu.Choose(streams.In, streams.Out, "Configure", sortItems(spec.items()))
	if errors.Is(err, menu.ErrNoInput) {
		paintUsage(streams.Out, configureSpec().help)
		return ExitOK
	}
	if err != nil {
		return failRuntime(streams, "configure", err)
	}
	fmt.Fprintln(streams.Out)
	if run, ok := spec.find(chosen.Command); ok {
		return run(ctx, guidedArgs(chosen.Command), streams)
	}
	return ExitOK
}

// guidedArgs makes a menu pick of revert a preview: the menu takes no flags, and a revert overwrites files.
func guidedArgs(page string) []string {
	if page == "revert" {
		return []string{"--dry-run"}
	}
	return nil
}

// configureArgs holds the flags the configure subcommands share.
type configureArgs struct {
	name      string
	path      string
	format    string
	pickerKey string
	agent     string
	apply     bool
	all       bool
	check     bool
	dryRun    bool
	models    bool
	snapshot  bool
	diff      bool
}

// parseConfigure parses the shared flags; code is -1 when the caller should continue.
func parseConfigure(name string, args []string, streams IO) (configureArgs, []string, int) {
	fs := flag.NewFlagSet("configure "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a := configureArgs{name: name}
	settings := filepath.Join(paths.ConfigDir(), "settings.json")
	fs.StringVar(&a.path, "path", settings, "settings file")
	fs.StringVar(&a.path, "out", settings, "settings file (alias for --path)")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.StringVar(&a.pickerKey, "picker-key", "", "VS Code setting that holds the model picker")
	fs.StringVar(&a.agent, "agent", "", "agent to show or edit (name or all)")
	fs.BoolVar(&a.apply, "apply", false, "write the planned VS Code edits")
	fs.BoolVar(&a.all, "all", false, "include disabled rows")
	fs.BoolVar(&a.check, "check", false, "verify without writing")
	fs.BoolVar(&a.dryRun, "dry-run", false, "preview without writing")
	fs.BoolVar(&a.models, "models", false, "print Databricks VS Code chat models JSON")
	fs.BoolVar(&a.snapshot, "snapshot", false, "history: save a settings snapshot")
	fs.BoolVar(&a.diff, "diff", false, "history: diff settings.json against the latest snapshot")
	pos, code := parseFlags(fs, args, streams, configureUsage(name, fs))
	if code != -1 {
		return a, nil, code
	}
	if a.format != "text" && a.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code configure %s: invalid --format %q (want text|json)\n", name, a.format)
		return a, nil, ExitUsage
	}
	return a, pos, -1
}

// configurePageFlags names the shared flags each page reads: -h lists only these, the parser accepts them all.
var configurePageFlags = map[string][]string{
	"agents": {"agent", "dry-run"}, "backup": {"out", "path"}, "databricks": {"all"},
	"fmt": {"check", "out", "path"}, "history": {"diff", "out", "path", "snapshot"}, "models": {"all", "check"},
	"provider": {"all", "check"}, "restore": {"out", "path"}, "revert": {"dry-run"}, "routing": {"dry-run"},
	"vscode": {"apply", "models", "picker-key"},
}

// configureUsage is one page's help: its usage line and, of the shared flag set, the flags that page reads.
func configureUsage(name string, fs *flag.FlagSet) func(io.Writer) {
	return func(w io.Writer) {
		var rows []helpRow
		for _, r := range flagRows(fs) {
			flagName := strings.TrimPrefix(r.name, "--")
			if flagName == "format" || slices.Contains(configurePageFlags[name], flagName) {
				rows = append(rows, r)
			}
		}
		args := ""
		for _, cmd := range configureSpec().commands {
			if cmd.name == name {
				args = cmd.args
			}
		}
		writeHelpPage(w, "configure "+name, []string{strings.TrimSpace(args + " [flags]")}, flagItems(rows), nil)
	}
}

// withEditor opens the vault, runs fn with a configure.Editor on it and renders the result.
func withEditor[T any](ctx context.Context, streams IO, a configureArgs,
	fn func(*configure.Editor) (T, error), text func(io.Writer, T)) int {
	name, format := a.name, a.format
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return failRuntime(streams, "configure "+name, err)
	}
	defer func() { _ = store.Close() }()
	editor, err := configure.New(store, configure.Options{})
	if err != nil {
		return failRuntime(streams, "configure "+name, err)
	}
	result, err := fn(editor)
	if err != nil {
		return failRuntime(streams, "configure "+name, err)
	}
	if format == "json" {
		return writeJSONExit(streams, result)
	}
	text(streams.Out, result)
	return ExitOK
}

func runConfigureFmt(_ context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("fmt", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure fmt", pos, a.format); code != -1 {
		return code
	}
	target, label := a.path, "changed"
	if a.check {
		scratch, err := scratchCopy(a.path)
		if err != nil {
			return failRuntime(streams, "configure fmt", err)
		}
		defer func() { _ = os.Remove(scratch) }()
		target, label = scratch, "would change"
	}
	res, err := configure.Format(target)
	if err != nil {
		return failRuntime(streams, "configure fmt", err)
	}
	exit := ExitOK
	if a.check && res.Changed {
		exit = ExitRuntime
	}
	if a.format == "json" {
		return max(exit, writeJSONExit(streams, res))
	}
	fmt.Fprintf(streams.Out, "%s: %t  bytes: %d -> %d  %s\n", label, res.Changed, res.BeforeBytes, res.AfterBytes, a.path)
	return exit
}

// scratchCopy lets --check run the real formatter on a throwaway copy, so the settings file is never written.
func scratchCopy(path string) (string, error) {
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

func runConfigureShow(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("show", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure show", pos, a.format); code != -1 {
		return code
	}
	return withEditor(ctx, streams, a, (*configure.Editor).Show,
		func(w io.Writer, s configure.Summary) {
			fmt.Fprintf(w, "%-14s %8s  %s\n", "OVERLAY", "BYTES", "EDITABLE")
			for _, o := range s.Overlays {
				fmt.Fprintf(w, "%-14s %8d  %t\n", o.Kind, o.Bytes, o.Editable)
			}
			fmt.Fprintf(w, "overlay bytes: %d  vault last change: %s\n",
				s.OverlayBytes, s.VaultLastChange.Local().Format(time.RFC3339))
		})
}

func runConfigureBackup(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("backup", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure backup", pos, a.format); code != -1 {
		return code
	}
	return saveSnapshot(ctx, streams, a)
}

func saveSnapshot(ctx context.Context, streams IO, a configureArgs) int {
	return withEditor(ctx, streams, a,
		func(e *configure.Editor) (configure.BackupInfo, error) { return e.Backup(a.path) },
		func(w io.Writer, b configure.BackupInfo) {
			fmt.Fprintf(w, "backup: %s  bytes: %d  %s\n", b.ID, b.Bytes, a.path)
		})
}

func listSnapshots(ctx context.Context, streams IO, a configureArgs) int {
	return withEditor(ctx, streams, a,
		func(e *configure.Editor) ([]configure.BackupInfo, error) {
			list, err := e.Backups()
			return nonNilSlice(list), err
		},
		func(w io.Writer, list []configure.BackupInfo) {
			if len(list) == 0 {
				fmt.Fprintln(w, "no settings backups (run 'claude-code configure backup')")
			}
			for _, b := range list {
				fmt.Fprintf(w, "%-32s %s  %d bytes\n", b.ID, b.CreatedAt.Local().Format(time.RFC3339), b.Bytes)
			}
		})
}

func runConfigureRestore(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("restore", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) > 1 {
		paintUsage(streams.Err, configureSpec().help)
		return ExitUsage
	}
	if len(pos) == 0 {
		return listSnapshots(ctx, streams, a)
	}
	return withEditor(ctx, streams, a,
		func(e *configure.Editor) (configure.RestoreResult, error) { return e.Restore(a.path, pos[0]) },
		func(w io.Writer, r configure.RestoreResult) {
			fmt.Fprintf(w, "restored: %s  changed: %t  previous saved as: %s\n", r.RestoredID, r.Changed, r.Previous.ID)
		})
}

func runConfigureHistory(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("history", args, streams)
	if code != -1 {
		return code
	}
	action := "log"
	switch {
	case len(pos) == 1: // the pre-flag spelling: history snapshot|log|diff
		action = pos[0]
	case a.snapshot:
		action = "snapshot"
	case a.diff:
		action = "diff"
	}
	switch {
	case len(pos) > 1:
	case action == "snapshot":
		return saveSnapshot(ctx, streams, a)
	case action == "log":
		return listSnapshots(ctx, streams, a)
	case action == "diff":
		return withVault(ctx, streams, a,
			func(store *vault.Store) (historyDiff, error) { return diffLatestSnapshot(store, a.path) },
			formatHistoryDiff)
	}
	fmt.Fprintln(streams.Err, "usage: claude-code configure history [--snapshot|--diff] [--path F] [--format text|json]")
	return ExitUsage
}

// withVault opens the vault, runs fn on it and renders the result as JSON or with text.
func withVault[T any](ctx context.Context, streams IO, a configureArgs,
	fn func(*vault.Store) (T, error), text func(io.Writer, T)) int {
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return failRuntime(streams, "configure "+a.name, err)
	}
	defer func() { _ = store.Close() }()
	result, err := fn(store)
	if err != nil {
		return failRuntime(streams, "configure "+a.name, err)
	}
	if a.format == "json" {
		return writeJSONExit(streams, result)
	}
	text(streams.Out, result)
	return ExitOK
}

type diffLine struct {
	Op   string `json:"op"`
	Text string `json:"text"`
}

type historyDiff struct {
	Snapshot string     `json:"snapshot"`
	Path     string     `json:"path"`
	Changed  bool       `json:"changed"`
	Lines    []diffLine `json:"lines"`
}

func diffLatestSnapshot(store *vault.Store, path string) (historyDiff, error) {
	ids, err := store.ListSettingsBackups()
	if err != nil {
		return historyDiff{}, err
	}
	if len(ids) == 0 {
		return historyDiff{}, errors.New("no settings snapshots (run 'claude-code configure history --snapshot')")
	}
	latest := ids[len(ids)-1]
	before, err := store.GetSettingsBackup(latest)
	if err != nil {
		return historyDiff{}, err
	}
	after, err := os.ReadFile(path)
	if err != nil {
		return historyDiff{}, fmt.Errorf("existing settings: %w", err)
	}
	lines := lineDiff(splitLines(before), splitLines(after))
	return historyDiff{Snapshot: latest, Path: path, Changed: !bytes.Equal(before, after), Lines: lines}, nil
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

func formatHistoryDiff(w io.Writer, d historyDiff) {
	theme := ansi.ThemeFor(w)
	fmt.Fprintf(w, "snapshot: %s  changed: %t\n", d.Snapshot, d.Changed)
	for _, line := range d.Lines {
		text := truncate80(line.Op+" "+line.Text, 80)
		if line.Op == "-" {
			text = theme.Err(text)
		} else {
			text = theme.OK(text)
		}
		fmt.Fprintln(w, text)
	}
}

// revertRecord is what the latest theme or editor apply saved in the vault cache so it can be undone later.
type revertRecord struct {
	Kind   string                 `json:"kind"`
	At     time.Time              `json:"at"`
	Theme  *configure.ThemeResult `json:"theme,omitempty"`
	VSCode []vscode.Backup        `json:"vscode,omitempty"`
}

const (
	revertCachePrefix = "configure-revert-"
	revertTheme       = "theme"
	revertVSCode      = "vscode"
	revertSettings    = "settings"
)

// saveRevert only warns on failure: the apply it records has already happened and its backups are on disk.
func saveRevert(ctx context.Context, streams IO, rec revertRecord) {
	rec.At = time.Now().UTC()
	raw, err := json.Marshal(rec)
	if err == nil {
		var store *vault.Store
		if store, err = openVaultStore(ctx, ""); err == nil {
			err = errors.Join(store.SetCache(revertCachePrefix+rec.Kind, raw), store.Close())
		}
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code configure: revert record not saved: %v\n", err)
	}
}

// latestRevert returns the newest stored record among kinds.
func latestRevert(store *vault.Store, kinds []string) (revertRecord, bool, error) {
	var latest revertRecord
	found := false
	for _, kind := range kinds {
		raw, ok, err := store.GetCache(revertCachePrefix + kind)
		if err != nil {
			return latest, false, err
		}
		if !ok {
			continue
		}
		var rec revertRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			return latest, false, fmt.Errorf("revert record %s: %w", kind, err)
		}
		if !found || rec.At.After(latest.At) {
			latest, found = rec, true
		}
	}
	return latest, found, nil
}

func (r revertRecord) targets() []string {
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

func (r revertRecord) restore() error {
	var errs []error
	if r.Theme != nil {
		errs = append(errs, configure.ThemeRevert(*r.Theme))
	}
	for _, b := range r.VSCode {
		errs = append(errs, vscode.Revert(b))
	}
	return errors.Join(errs...)
}

type revertReport struct {
	Kind    string                   `json:"kind"`
	ID      string                   `json:"id"`
	Targets []string                 `json:"targets"`
	DryRun  bool                     `json:"dry_run"`
	Applied bool                     `json:"applied"`
	Restore *configure.RestoreResult `json:"restore,omitempty"`
}

func runConfigureRevert(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("revert", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure revert", pos, a.format); code != -1 {
		return code
	}
	return withVault(ctx, streams, a, func(store *vault.Store) (revertReport, error) {
		report, found, err := revertApplied(store, []string{revertTheme, revertVSCode}, a.dryRun)
		if found || err != nil {
			return report, err
		}
		return revertSnapshot(store, a)
	}, formatRevertText)
}

// revertApplied undoes the newest recorded apply among kinds and drops its record; found is false when none exists.
func revertApplied(store *vault.Store, kinds []string, dryRun bool) (revertReport, bool, error) {
	rec, found, err := latestRevert(store, kinds)
	if err != nil || !found {
		return revertReport{}, false, err
	}
	report := revertReport{Kind: rec.Kind, ID: rec.At.Format(time.RFC3339), Targets: nonNilSlice(rec.targets()),
		DryRun: dryRun}
	if dryRun {
		return report, true, nil
	}
	if err := rec.restore(); err != nil {
		return report, true, err
	}
	report.Applied = true
	return report, true, store.DeleteCache(revertCachePrefix + rec.Kind)
}

// revertSnapshot restores the newest settings snapshot; Restore first saves the current file as a new snapshot.
func revertSnapshot(store *vault.Store, a configureArgs) (revertReport, error) {
	ids, err := store.ListSettingsBackups()
	if err != nil {
		return revertReport{}, err
	}
	if len(ids) == 0 {
		return revertReport{}, errors.New("nothing to revert: no theme or editor backup and no settings snapshot")
	}
	report := revertReport{Kind: revertSettings, ID: ids[len(ids)-1], Targets: []string{a.path}, DryRun: a.dryRun}
	if a.dryRun {
		return report, nil
	}
	editor, err := configure.New(store, configure.Options{})
	if err != nil {
		return report, err
	}
	res, err := editor.Restore(a.path, report.ID)
	if err != nil {
		return report, err
	}
	report.Applied, report.Restore = true, &res
	return report, nil
}

func formatRevertText(w io.Writer, r revertReport) {
	verb := "reverted"
	if r.DryRun {
		verb = "would revert"
	}
	fmt.Fprintf(w, "%s: %s  from: %s\n", verb, r.Kind, r.ID)
	for _, target := range r.Targets {
		fmt.Fprintln(w, truncate80("  "+target, 80))
	}
	if r.DryRun {
		fmt.Fprintln(w, "dry run: nothing written (run 'claude-code configure revert' to apply)")
	}
	if r.Restore != nil {
		fmt.Fprintf(w, "changed: %t  previous saved as: %s\n", r.Restore.Changed, r.Restore.Previous.ID)
	}
}

// vscodeTarget is one located settings file and, with --picker-key, the edits planned or written for it.
type vscodeTarget struct {
	Edition string        `json:"edition"`
	Path    string        `json:"path"`
	Exists  bool          `json:"exists"`
	Edits   []vscode.Edit `json:"edits,omitempty"`
	Applied bool          `json:"applied"`
	Backup  string        `json:"backup,omitempty"`
	Error   string        `json:"error,omitempty"`
	backup  *vscode.Backup
}

func runConfigureVSCode(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("vscode", args, streams)
	if code != -1 {
		return code
	}
	if a.models {
		return runConfigureVSCodeModels(ctx, streams)
	}
	if len(pos) > 0 || (a.apply && a.pickerKey == "") {
		fmt.Fprintln(streams.Err, "usage: claude-code configure vscode [--models | --picker-key K [--apply]] [--format text|json]")
		return ExitUsage
	}
	targets, err := vscodeTargets(ctx, a)
	if err != nil {
		return failRuntime(streams, "configure vscode", err)
	}
	exit, backups := vscodeOutcome(targets)
	if len(backups) > 0 {
		saveRevert(ctx, streams, revertRecord{Kind: revertVSCode, VSCode: backups})
	}
	ext, extErr := stageVSCodeDatabricksExtension(ctx)
	if extErr != nil {
		exit = ExitRuntime
	}
	if a.format == "json" {
		payload := struct {
			Targets   []vscodeTarget          `json:"targets"`
			Extension *vscode.ExtensionResult `json:"extension,omitempty"`
			Error     string                  `json:"error,omitempty"`
		}{Targets: targets, Extension: ext}
		if extErr != nil {
			payload.Error = extErr.Error()
		}
		return max(exit, writeJSONExit(streams, payload))
	}
	formatVSCodeText(streams.Out, targets, ext, extErr)
	return exit
}

// vscodeOutcome is the exit code (runtime when any target failed) and the backups the applied targets left.
func vscodeOutcome(targets []vscodeTarget) (int, []vscode.Backup) {
	exit := ExitOK
	var backups []vscode.Backup
	for _, t := range targets {
		if t.Error != "" {
			exit = ExitRuntime
		}
		if t.backup != nil {
			backups = append(backups, *t.backup)
		}
	}
	return exit, backups
}

// vscodeTargets locates every edition's settings and plans (or with --apply writes) the picker for each.
func vscodeTargets(ctx context.Context, a configureArgs) ([]vscodeTarget, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	locations, err := vscode.Locate(vscode.Locations{OS: runtime.GOOS, Home: home})
	if err != nil {
		return nil, err
	}
	desired, err := vscodeDesired(ctx, a.pickerKey)
	if err != nil {
		return nil, err
	}
	targets := make([]vscodeTarget, 0, len(locations))
	for _, loc := range locations {
		targets = append(targets, planVSCode(loc, desired, a.apply))
	}
	return targets, nil
}

// vscodeDesired builds the picker request from the live inventory; no picker key means locate only.
func vscodeDesired(ctx context.Context, pickerKey string) (*vscode.Desired, error) {
	if pickerKey == "" {
		return nil, nil
	}
	in, err := loadPickInput(ctx, "", resolveFlags{})
	if err != nil {
		return nil, err
	}
	return &vscode.Desired{Models: &in.Inventory, PickerKey: pickerKey}, nil
}

func planVSCode(loc vscode.Location, desired *vscode.Desired, apply bool) vscodeTarget {
	t := vscodeTarget{Edition: string(loc.Edition), Path: loc.SettingsPath, Exists: loc.Exists}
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
		t.Backup, t.backup = applied.Backup.Path, applied.Backup
	}
	return t
}

func formatVSCodeText(w io.Writer, targets []vscodeTarget, ext *vscode.ExtensionResult, extErr error) {
	for _, t := range targets {
		fmt.Fprintln(w, truncate80(fmt.Sprintf("%-16s exists=%-5t %s", t.Edition, t.Exists, t.Path), 80))
		for _, e := range t.Edits {
			fmt.Fprintln(w, truncate80(fmt.Sprintf("  %-7s %s  (%d bytes)", e.Action, e.Key, len(e.NewValue)), 80))
		}
		if t.Applied {
			fmt.Fprintln(w, truncate80("  written; backup: "+t.Backup, 80))
		}
		if t.Error != "" {
			fmt.Fprintln(w, truncate80("  error: "+t.Error, 80))
		}
	}
	if ext != nil {
		fmt.Fprintf(w, "extension %-36s profiles=%d stage=%s\n", ext.ID, len(ext.Profiles), ext.StageDir)
		for _, p := range ext.Profiles {
			fmt.Fprintf(w, "  tab: %s\n", vscode.ProfileTabLabel(p))
		}
		for _, link := range ext.Linked {
			fmt.Fprintf(w, "  linked: %s\n", link)
		}
	}
	if extErr != nil {
		fmt.Fprintf(w, "  extension error: %v\n", extErr)
	}
}

type desktopReport struct {
	Location desktop.Location `json:"location"`
	Servers  []desktop.Server `json:"servers"`
}

func runConfigureDesktop(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("configure desktop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	profile := fs.String("profile", "", "configure Claude Desktop gateway profile for this profile")
	root := fs.String("root", "", "Claude Desktop 3P config directory override")
	revert := fs.Bool("revert", false, "revert the Claude Desktop gateway profile")
	dryRun := fs.Bool("dry-run", false, "preview gateway profile changes without writing")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code configure desktop [--format text|json]\n"+
			"       claude-code configure desktop --profile P [--dry-run] [--root DIR]\n"+
			"       claude-code configure desktop --revert [--dry-run] [--root DIR]"))
	if code != -1 {
		return code
	}
	if *profile != "" || *revert || *dryRun || *root != "" {
		if len(pos) > 0 || (*profile != "" && *revert) {
			fmt.Fprintln(streams.Err, "claude-code configure desktop: use --profile P or --revert without extra args")
			return ExitUsage
		}
		return runConfigureDesktopGateway(ctx, *profile, *root, *revert, *dryRun, streams)
	}
	if code := checkTextJSON(streams, "configure desktop", pos, *format); code != -1 {
		return code
	}
	loc, err := desktop.Locate()
	if err != nil {
		return failRuntime(streams, "configure desktop", err)
	}
	report := desktopReport{Location: loc, Servers: []desktop.Server{}}
	if loc.Exists {
		view, err := desktop.Read(loc.Path)
		if err != nil {
			return failRuntime(streams, "configure desktop", err)
		}
		report.Servers = nonNilSlice(view.Servers)
	}
	if *format == "json" {
		return writeJSONExit(streams, report)
	}
	fmt.Fprintln(streams.Out, truncate80(fmt.Sprintf("config: %s  exists: %t", loc.Path, loc.Exists), 80))
	for _, s := range report.Servers {
		line := fmt.Sprintf("  %-20s %s  env: %d", s.Name, s.Command, len(s.EnvNames))
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

type themeReport struct {
	Dir     string                  `json:"dir"`
	Applied bool                    `json:"applied"`
	Edits   []configure.ThemeEdit   `json:"edits"`
	Backups []configure.ThemeBackup `json:"backups,omitempty"`
}

func runConfigureTheme(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("configure theme", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := filepath.Join(paths.ConfigDir(), "theme")
	a := configureArgs{name: "theme"}
	fs.StringVar(&dir, "dir", dir, "theme directory")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.BoolVar(&a.dryRun, "dry-run", false, "plan edits without writing files")
	fs.BoolVar(&a.apply, "apply", false, "write planned theme edits")
	revert := fs.Bool("revert", false, "undo the latest theme apply")
	pos, code := parseFlags(fs, args, streams, configureSpec().usage("theme"))
	if code != -1 {
		return code
	}
	action := strings.Join(pos, " ")
	if !slices.Contains([]string{"", "apply", "revert"}, action) {
		fmt.Fprintf(streams.Err, "claude-code configure theme: unexpected arguments %q\n", pos)
		return ExitUsage
	}
	if a.format != "text" && a.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code configure theme: invalid --format %q (want text|json)\n", a.format)
		return ExitUsage
	}
	if *revert || action == "revert" {
		return revertThemeApply(ctx, streams, a)
	}
	write := (a.apply || action == "apply") && !a.dryRun
	return execConfigureTheme(ctx, streams, dir, a.format, write)
}

func revertThemeApply(ctx context.Context, streams IO, a configureArgs) int {
	return withVault(ctx, streams, a, func(store *vault.Store) (revertReport, error) {
		report, found, err := revertApplied(store, []string{revertTheme}, a.dryRun)
		if err == nil && !found {
			err = errors.New("no theme backup to revert (run 'claude-code configure theme --apply')")
		}
		return report, err
	}, formatRevertText)
}

func execConfigureTheme(ctx context.Context, streams IO, dir, format string, write bool) int {
	targets, err := configure.ThemeTargets(dir, configure.DefaultThemeResolver)
	if err != nil {
		return failRuntime(streams, "configure theme", err)
	}
	edits, err := configure.ThemePlan(dir, targets)
	if err != nil {
		return failRuntime(streams, "configure theme", err)
	}
	report := themeReport{Dir: dir, Edits: nonNilSlice(edits)}
	if write {
		backupsDir := filepath.Join(paths.StateDir(), "backups", "theme")
		res, err := configure.ThemeApply(edits, backupsDir)
		if err != nil {
			return failRuntime(streams, "configure theme", err)
		}
		report.Applied, report.Backups = true, nonNilSlice(res.Backups)
		if len(res.Backups) > 0 {
			saveRevert(ctx, streams, revertRecord{Kind: revertTheme, Theme: &res})
		}
	}
	if format == "json" {
		return writeJSONExit(streams, report)
	}
	formatThemeText(streams.Out, report)
	return ExitOK
}

func formatThemeText(w io.Writer, report themeReport) {
	for _, e := range report.Edits {
		label := e.Source
		if e.Key != "" {
			label = e.Source + ":" + e.Key
		}
		line := fmt.Sprintf("%-7s %-14s %s", e.Action, e.Tool, label)
		if e.Reason != "" {
			line += "  (" + e.Reason + ")"
		}
		fmt.Fprintln(w, truncate80(line, 80))
	}
	if report.Applied {
		fmt.Fprintf(w, "applied (%d backup(s))\n", len(report.Backups))
	}
}
