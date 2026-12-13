package cli

import (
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

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/desktop"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/vscode"
	"github.com/edotau/claude-code/internal/tui"
	"github.com/edotau/claude-code/internal/verb"
)

// NewConfigureVerb returns the top-level "configure" verb: guided setup pages over settings, routing and editors.
func NewConfigureVerb() verb.Verb {
	return verb.Verb{
		Name:    "configure",
		Summary: "guided setup: providers, routing, theme, editors, settings backups",
		Run:     runConfigure,
	}
}

var configureValueFlags = []string{"path", "out", "format", "picker-key", "vault", "dir", "agent", "profile", "root"}

// configureSpec is a function, not a variable: the handlers print usage, which reads this list.
func configureSpec() verb.Spec {
	return verb.Spec{
		Name:       "configure",
		Synopsis:   []string{"[<page>] [flags]", "<page> -h"},
		ValueFlags: configureValueFlags,
		Commands: []verb.Command{
			{Name: "desktop", Group: "EDITORS", Summary: "list Claude Desktop MCP servers, or set its gateway profile", Run: runConfigureDesktop},
			{Name: "theme", Group: "EDITORS", Summary: "plan, apply or revert theme files", Run: runConfigureTheme},
			{Name: "vscode", Group: "EDITORS", Summary: "locate VS Code settings; plan or write the picker", Run: runConfigureVSCode},
			{Name: "agents", Group: "ROUTING", Args: "[<agent> k=v...]", Summary: "show or set per-agent routing and model pins", Run: runConfigureAgents},
			{Name: "databricks", Group: "ROUTING", Summary: "Databricks profiles, sign-in state, or --only preset", Run: runConfigureDatabricks},
			{Name: "models", Group: "ROUTING", Summary: "list pinned models and the model catalog", Run: runConfigureModels},
			{Name: "provider", Group: "ROUTING", Args: "[<profile>] [<name> provider=<p> k=v...]", Summary: "list or edit provider and profile rows", Run: runConfigureProvider},
			{Name: "remote", Group: "ROUTING", Summary: "tailnet machines and ssh reachability (read-only)", Run: runConfigureRemote},
			{Name: "routing", Group: "ROUTING", Args: "[<key>=<value>...]", Summary: "show or set routing pool, pins and tiers", Run: runConfigureRouting},
			{Name: "backup", Group: "SETTINGS", Summary: "snapshot settings.json into the vault", Run: runConfigureBackup},
			{Name: "fmt", Group: "SETTINGS", Summary: "reformat settings.json (whitespace only)", Run: runConfigureFmt},
			{Name: "history", Group: "SETTINGS", Summary: "save, list or diff settings snapshots", Run: runConfigureHistory},
			{Name: "restore", Group: "SETTINGS", Args: "[<id>]", Summary: "list snapshots, or restore one", Run: runConfigureRestore},
			{Name: "revert", Group: "SETTINGS", Summary: "undo the latest theme/editor apply, else restore a snapshot", Run: runConfigureRevert},
			{Name: "show", Group: "SETTINGS", Summary: "list stored vault overlays and their sizes", Run: runConfigureShow},
		},
		Notes:    []string{"Bare on a terminal opens the guided page menu."},
		Fallback: runConfigureGuided,
	}
}

func runConfigure(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, configureSpec())
}

// runConfigureGuided opens the page menu on a terminal; without one (or with stray flags) it prints the help.
func runConfigureGuided(ctx context.Context, args []string, streams verb.IO) int {
	if len(args) > 0 || !ansi.IsTTY(streams.Out) {
		verb.PaintUsage(streams.Out, configureSpec().Help)
		return verb.ExitOK
	}
	spec := configureSpec()
	chosen, err := tui.Choose(streams.In, streams.Out, "Configure", verb.SortItems(spec.Items()))
	if errors.Is(err, tui.ErrNoInput) {
		verb.PaintUsage(streams.Out, configureSpec().Help)
		return verb.ExitOK
	}
	if err != nil {
		return verb.FailRuntime(streams, "configure", err)
	}
	fmt.Fprintln(streams.Out)
	if run, ok := spec.Find(chosen.Command); ok {
		return run(ctx, configure.GuidedArgs(chosen.Command), streams)
	}
	return verb.ExitOK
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
	dedup     bool
	dryRun    bool
	models    bool
	only      bool
	revert    bool
	snapshot  bool
	diff      bool
}

// parseConfigure parses the shared flags; code is -1 when the caller should continue.
func parseConfigure(name string, args []string, streams verb.IO) (configureArgs, []string, int) {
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
	fs.BoolVar(&a.dedup, "dedup", false, "fmt: drop top-level keys identical to template.json")
	fs.BoolVar(&a.dryRun, "dry-run", false, "preview without writing")
	fs.BoolVar(&a.models, "models", false, "print Databricks VS Code chat models JSON")
	fs.BoolVar(&a.only, "only", false, "databricks: pin all agents and pool to Databricks only")
	fs.BoolVar(&a.revert, "revert", false, "databricks: restore pre-Databricks-only state")
	fs.BoolVar(&a.snapshot, "snapshot", false, "history: save a settings snapshot")
	fs.BoolVar(&a.diff, "diff", false, "history: diff settings.json against the latest snapshot")
	pos, code := verb.ParseFlags(fs, args, streams, configureUsage(name, fs))
	if code != -1 {
		return a, nil, code
	}
	if a.format != "text" && a.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code configure %s: invalid --format %q (want text|json)\n", name, a.format)
		return a, nil, verb.ExitUsage
	}
	return a, pos, -1
}

// configurePageFlags names the shared flags each page reads: -h lists only these, the parser accepts them all.
var configurePageFlags = map[string][]string{
	"agents": {"agent", "dry-run"}, "backup": {"out", "path"}, "databricks": {"all", "dry-run", "only", "revert"},
	"fmt": {"check", "dedup", "out", "path"}, "history": {"diff", "out", "path", "snapshot"}, "models": {"all", "check"},
	"provider": {"all", "check"}, "restore": {"out", "path"}, "revert": {"dry-run"}, "routing": {"dry-run"},
	"vscode": {"apply", "models", "picker-key"},
}

// configureUsage is one page's help: its usage line and, of the shared flag set, the flags that page reads.
func configureUsage(name string, fs *flag.FlagSet) func(io.Writer) {
	return func(w io.Writer) {
		var rows []verb.HelpRow
		for _, r := range verb.FlagRows(fs) {
			flagName := strings.TrimPrefix(r.Name, "--")
			if flagName == "format" || slices.Contains(configurePageFlags[name], flagName) {
				rows = append(rows, r)
			}
		}
		args := ""
		for _, cmd := range configureSpec().Commands {
			if cmd.Name == name {
				args = cmd.Args
			}
		}
		verb.WriteHelpPage(w, "configure "+name, []string{strings.TrimSpace(args + " [flags]")}, verb.FlagItems(rows), nil)
	}
}

// withEditor opens the vault, runs fn with a configure.Editor on it and renders the result.
func withEditor[T any](ctx context.Context, streams verb.IO, a configureArgs,
	fn func(*configure.Editor) (T, error), text func(io.Writer, T)) int {
	name, format := a.name, a.format
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		return verb.FailRuntime(streams, "configure "+name, err)
	}
	defer func() { _ = store.Close() }()
	editor, err := configure.New(store, configure.Options{})
	if err != nil {
		return verb.FailRuntime(streams, "configure "+name, err)
	}
	result, err := fn(editor)
	if err != nil {
		return verb.FailRuntime(streams, "configure "+name, err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, result)
	}
	text(streams.Out, result)
	return verb.ExitOK
}

func runConfigureFmt(_ context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("fmt", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure fmt", pos, a.format); code != -1 {
		return code
	}
	target, label := a.path, "changed"
	if a.check {
		scratch, err := configure.ScratchCopy(a.path)
		if err != nil {
			return verb.FailRuntime(streams, "configure fmt", err)
		}
		defer func() { _ = os.Remove(scratch) }()
		target, label = scratch, "would change"
	}
	res, err := configure.FormatWithOptions(target, configure.FormatOptions{DedupTemplate: a.dedup})
	if err != nil {
		return verb.FailRuntime(streams, "configure fmt", err)
	}
	exit := verb.ExitOK
	if a.check && res.Changed {
		exit = verb.ExitRuntime
	}
	if a.format == "json" {
		return max(exit, verb.WriteJSONExit(streams, res))
	}
	fmt.Fprintf(streams.Out, "%s: %t  bytes: %d -> %d  %s\n", label, res.Changed, res.BeforeBytes, res.AfterBytes, a.path)
	if len(res.Deduped) > 0 {
		fmt.Fprintf(streams.Out, "deduped template keys: %s\n", strings.Join(res.Deduped, ", "))
	}
	return exit
}

func runConfigureShow(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("show", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure show", pos, a.format); code != -1 {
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

func runConfigureBackup(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("backup", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure backup", pos, a.format); code != -1 {
		return code
	}
	return saveSnapshot(ctx, streams, a)
}

func saveSnapshot(ctx context.Context, streams verb.IO, a configureArgs) int {
	return withEditor(ctx, streams, a,
		func(e *configure.Editor) (configure.BackupInfo, error) { return e.Backup(a.path) },
		func(w io.Writer, b configure.BackupInfo) {
			fmt.Fprintf(w, "backup: %s  bytes: %d  %s\n", b.ID, b.Bytes, a.path)
		})
}

func listSnapshots(ctx context.Context, streams verb.IO, a configureArgs) int {
	return withEditor(ctx, streams, a,
		func(e *configure.Editor) ([]configure.BackupInfo, error) {
			list, err := e.Backups()
			return verb.NonNilSlice(list), err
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

func runConfigureRestore(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("restore", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) > 1 {
		verb.PaintUsage(streams.Err, configureSpec().Help)
		return verb.ExitUsage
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

func runConfigureHistory(ctx context.Context, args []string, streams verb.IO) int {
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
			func(store *vault.Store) (configure.HistoryDiff, error) {
				return configure.DiffLatestSnapshot(store, a.path)
			},
			configure.FormatHistoryDiff)
	}
	fmt.Fprintln(streams.Err, "usage: claude-code configure history [--snapshot|--diff] [--path F] [--format text|json]")
	return verb.ExitUsage
}

// withVault opens the vault, runs fn on it and renders the result as JSON or with text.
func withVault[T any](ctx context.Context, streams verb.IO, a configureArgs,
	fn func(*vault.Store) (T, error), text func(io.Writer, T)) int {
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		return verb.FailRuntime(streams, "configure "+a.name, err)
	}
	defer func() { _ = store.Close() }()
	result, err := fn(store)
	if err != nil {
		return verb.FailRuntime(streams, "configure "+a.name, err)
	}
	if a.format == "json" {
		return verb.WriteJSONExit(streams, result)
	}
	text(streams.Out, result)
	return verb.ExitOK
}

// saveRevert only warns on failure: the apply it records has already happened and its backups are on disk.
func saveRevert(ctx context.Context, streams verb.IO, rec configure.RevertRecord) {
	rec.At = time.Now().UTC()
	raw, err := json.Marshal(rec)
	if err == nil {
		var store *vault.Store
		if store, err = gateway.OpenVaultStore(ctx, ""); err == nil {
			err = errors.Join(store.SetCache(configure.RevertCachePrefix+rec.Kind, raw), store.Close())
		}
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code configure: revert record not saved: %v\n", err)
	}
}

func runConfigureRevert(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("revert", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure revert", pos, a.format); code != -1 {
		return code
	}
	return withVault(ctx, streams, a, func(store *vault.Store) (configure.RevertReport, error) {
		report, found, err := revertApplied(store, []string{configure.RevertTheme, configure.RevertVSCode}, a.dryRun)
		if found || err != nil {
			return report, err
		}
		return revertSnapshot(store, a)
	}, configure.FormatRevertText)
}

// revertApplied undoes the newest recorded apply among kinds and drops its record; found is false when none exists.
func revertApplied(store *vault.Store, kinds []string, dryRun bool) (configure.RevertReport, bool, error) {
	rec, found, err := configure.LatestRevert(store, kinds)
	if err != nil || !found {
		return configure.RevertReport{}, false, err
	}
	report := configure.RevertReport{Kind: rec.Kind, ID: rec.At.Format(time.RFC3339), Targets: verb.NonNilSlice(rec.Targets()),
		DryRun: dryRun}
	if dryRun {
		return report, true, nil
	}
	if err := rec.Restore(); err != nil {
		return report, true, err
	}
	report.Applied = true
	return report, true, store.DeleteCache(configure.RevertCachePrefix + rec.Kind)
}

// revertSnapshot restores the newest settings snapshot; Restore first saves the current file as a new snapshot.
func revertSnapshot(store *vault.Store, a configureArgs) (configure.RevertReport, error) {
	ids, err := store.ListSettingsBackups()
	if err != nil {
		return configure.RevertReport{}, err
	}
	if len(ids) == 0 {
		return configure.RevertReport{}, errors.New("nothing to revert: no theme or editor backup and no settings snapshot")
	}
	report := configure.RevertReport{Kind: configure.RevertSettings, ID: ids[len(ids)-1], Targets: []string{a.path}, DryRun: a.dryRun}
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

func runConfigureVSCode(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("vscode", args, streams)
	if code != -1 {
		return code
	}
	if a.models {
		return runConfigureVSCodeModels(ctx, streams)
	}
	if len(pos) > 0 {
		fmt.Fprintln(streams.Err, "usage: claude-code configure vscode [--models | [--picker-key K] [--apply]] [--format text|json]")
		return verb.ExitUsage
	}
	targets, err := vscodeTargets(ctx, a)
	if err != nil {
		return verb.FailRuntime(streams, "configure vscode", err)
	}
	exit, backups := vscodeOutcome(targets)
	if len(backups) > 0 {
		saveRevert(ctx, streams, configure.RevertRecord{Kind: configure.RevertVSCode, VSCode: backups})
	}
	ext, health, extErr := stageVSCodeDatabricksExtension(ctx, a.apply)
	if extErr != nil {
		exit = verb.ExitRuntime
	}
	if a.format == "json" {
		payload := struct {
			Targets    []configure.VSCodeTarget `json:"targets"`
			Extension  *vscode.ExtensionResult  `json:"extension,omitempty"`
			Extensions []vscode.ExtensionHealth `json:"extensions,omitempty"`
			Error      string                   `json:"error,omitempty"`
		}{Targets: targets, Extension: ext, Extensions: health}
		if extErr != nil {
			payload.Error = extErr.Error()
		}
		return max(exit, verb.WriteJSONExit(streams, payload))
	}
	configure.FormatVSCodeText(streams.Out, targets, ext, health, extErr)
	return exit
}

// vscodeOutcome is the exit code (runtime when any target failed) and the backups the applied targets left.
func vscodeOutcome(targets []configure.VSCodeTarget) (int, []vscode.Backup) {
	exit := verb.ExitOK
	var backups []vscode.Backup
	for _, t := range targets {
		if t.Error != "" {
			exit = verb.ExitRuntime
		}
		if t.Snapshot != nil {
			backups = append(backups, *t.Snapshot)
		}
	}
	return exit, backups
}

// vscodeTargets locates every edition's settings and plans (or with --apply writes) the picker for each.
func vscodeTargets(ctx context.Context, a configureArgs) ([]configure.VSCodeTarget, error) {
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
	targets := make([]configure.VSCodeTarget, 0, len(locations))
	for _, loc := range locations {
		targets = append(targets, configure.PlanVSCode(loc, desired, a.apply))
	}
	return targets, nil
}

// vscodeDesired builds the picker request from the live inventory; no picker key means locate only.
func vscodeDesired(ctx context.Context, pickerKey string) (*vscode.Desired, error) {
	if pickerKey == "" {
		return nil, nil
	}
	in, err := gateway.LoadPickInput(ctx, "", gateway.ResolveFlags{})
	if err != nil {
		return nil, err
	}
	return &vscode.Desired{Models: &in.Inventory, PickerKey: pickerKey}, nil
}

func runConfigureDesktop(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("configure desktop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	profile := fs.String("profile", "", "configure Claude Desktop gateway profile for this profile")
	root := fs.String("root", "", "Claude Desktop 3P config directory override")
	revert := fs.Bool("revert", false, "revert the Claude Desktop gateway profile")
	dryRun := fs.Bool("dry-run", false, "preview gateway profile changes without writing")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code configure desktop [--format text|json]\n"+
			"       claude-code configure desktop --profile P [--dry-run] [--root DIR]\n"+
			"       claude-code configure desktop --revert [--dry-run] [--root DIR]"))
	if code != -1 {
		return code
	}
	if *profile != "" || *revert || *dryRun || *root != "" {
		if len(pos) > 0 || (*profile != "" && *revert) {
			fmt.Fprintln(streams.Err, "claude-code configure desktop: use --profile P or --revert without extra args")
			return verb.ExitUsage
		}
		return gateway.RunConfigureDesktopGateway(ctx, *profile, *root, *revert, *dryRun, streams)
	}
	if code := verb.CheckTextJSON(streams, "configure desktop", pos, *format); code != -1 {
		return code
	}
	loc, err := desktop.Locate()
	if err != nil {
		return verb.FailRuntime(streams, "configure desktop", err)
	}
	report := configure.DesktopReport{Location: loc, Servers: []desktop.Server{}}
	if loc.Exists {
		view, err := desktop.Read(loc.Path)
		if err != nil {
			return verb.FailRuntime(streams, "configure desktop", err)
		}
		report.Servers = verb.NonNilSlice(view.Servers)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("config: %s  exists: %t", loc.Path, loc.Exists), 80))
	for _, s := range report.Servers {
		line := fmt.Sprintf("  %-20s %s  env: %d", s.Name, s.Command, len(s.EnvNames))
		fmt.Fprintln(streams.Out, textx.Truncate(line, 80))
	}
	return verb.ExitOK
}

func runConfigureTheme(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("configure theme", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := filepath.Join(paths.ConfigDir(), "theme")
	a := configureArgs{name: "theme"}
	fs.StringVar(&dir, "dir", dir, "theme directory")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.BoolVar(&a.dryRun, "dry-run", false, "plan edits without writing files")
	fs.BoolVar(&a.apply, "apply", false, "write planned theme edits")
	revert := fs.Bool("revert", false, "undo the latest theme apply")
	pos, code := verb.ParseFlags(fs, args, streams, configureSpec().Usage("theme"))
	if code != -1 {
		return code
	}
	action := strings.Join(pos, " ")
	if !slices.Contains([]string{"", "apply", "revert"}, action) {
		fmt.Fprintf(streams.Err, "claude-code configure theme: unexpected arguments %q\n", pos)
		return verb.ExitUsage
	}
	if a.format != "text" && a.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code configure theme: invalid --format %q (want text|json)\n", a.format)
		return verb.ExitUsage
	}
	if *revert || action == "revert" {
		return revertThemeApply(ctx, streams, a)
	}
	write := (a.apply || action == "apply") && !a.dryRun
	return execConfigureTheme(ctx, streams, dir, a.format, write)
}

func revertThemeApply(ctx context.Context, streams verb.IO, a configureArgs) int {
	return withVault(ctx, streams, a, func(store *vault.Store) (configure.RevertReport, error) {
		report, found, err := revertApplied(store, []string{configure.RevertTheme}, a.dryRun)
		if err == nil && !found {
			err = errors.New("no theme backup to revert (run 'claude-code configure theme --apply')")
		}
		return report, err
	}, configure.FormatRevertText)
}

func execConfigureTheme(ctx context.Context, streams verb.IO, dir, format string, write bool) int {
	targets, err := configure.ThemeTargets(dir, configure.DefaultThemeResolver)
	if err != nil {
		return verb.FailRuntime(streams, "configure theme", err)
	}
	edits, err := configure.ThemePlan(dir, targets)
	if err != nil {
		return verb.FailRuntime(streams, "configure theme", err)
	}
	report := configure.ThemeReport{Dir: dir, Edits: verb.NonNilSlice(edits)}
	if write {
		backupsDir := filepath.Join(paths.StateDir(), "backups", "theme")
		res, err := configure.ThemeApply(edits, backupsDir)
		if err != nil {
			return verb.FailRuntime(streams, "configure theme", err)
		}
		report.Applied, report.Backups = true, verb.NonNilSlice(res.Backups)
		if len(res.Backups) > 0 {
			saveRevert(ctx, streams, configure.RevertRecord{Kind: configure.RevertTheme, Theme: &res})
		}
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	configure.FormatThemeText(streams.Out, report)
	return verb.ExitOK
}

func runConfigureModelsCheck(ctx context.Context, a configureArgs, streams verb.IO) int {
	env, err := openDbxEnv(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "configure models --check", err)
	}
	dbxRep, err := buildDatabricksReport(ctx, env, a.all)
	env.Close()
	if err != nil {
		return verb.FailRuntime(streams, "configure models --check", err)
	}
	in, err := gateway.LoadPickInput(ctx, "", gateway.ResolveFlags{})
	if err != nil {
		return verb.FailRuntime(streams, "configure models --check", err)
	}
	rep := buildModelDiscoveryCheck(dbxRep, in.Inventory)
	return renderPage(streams, a, rep, nil, configure.FormatModelDiscoveryCheckText)
}

func buildModelDiscoveryCheck(dbxRep configure.DatabricksReport, inv reach.Inventory) configure.ModelDiscoveryCheckReport {
	accounts := make([]configure.DatabricksAccountSummary, 0, len(dbxRep.Checks))
	for _, ch := range dbxRep.Checks {
		ready := 0
		for _, m := range ch.Models {
			if m.Ready && gateway.ChatWireEligible(route.ProviderDatabricks, m.Wire) {
				ready++
			}
		}
		accounts = append(accounts, configure.DatabricksAccountSummary{Account: ch.Account, ReadyModels: ready})
	}
	return configure.ModelDiscoveryCheckReport{
		Accounts: accounts,
		Group1: []configure.AgentModelGroupSummary{
			configure.SummarizeAgentSurface("claude", "group1:single-family", route.AgentClaude, "", inv),
			configure.SummarizeAgentSurface("codex", "group1:single-family", route.AgentCodex, "", inv),
			configure.SummarizeAgentSurface("gemini", "group1:single-family", route.AgentGemini, "", inv),
		},
		Group2: []configure.AgentModelGroupSummary{
			configure.SummarizeAgentSurface("opencode", "group2:discovery", route.AgentOpencode, "", inv),
			configure.SummarizeAgentSurface("copilot", "group2:discovery", route.AgentCopilot, "", inv),
			configure.SummarizeAgentSurface("pi", "group2:discovery", "", route.RunnerPi, inv),
		},
	}
}

func runConfigureVSCodeModels(ctx context.Context, streams verb.IO) int {
	env, err := openDbxEnv(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "configure vscode --models", err)
	}
	defer env.Close()
	report, err := buildDatabricksReport(ctx, env, false)
	if err != nil {
		return verb.FailRuntime(streams, "configure vscode --models", err)
	}
	cat, _ := gateway.LoadModelCatalog(env.Store)
	holds := filepath.Join(paths.StateDir(), "providers", "login-state.json")
	verified, err := vscode.LoadVSCodeVerified(ctx, filepath.Join(paths.StateDir(), "providers", "reach.db"))
	if err != nil {
		fmt.Fprintln(streams.Err, "not verified: run claude-code gateway models --discover")
	}
	checks := append(gateway.UltraVSCodeChecks(ctx, env.Store, env.Reg, cat), report.Checks...)
	checks = append(checks, gateway.AIGatewayVSCodeChecks(ctx, env.Reg, report.Checks)...)
	checks = append(checks, gateway.GoogleVSCodeChecks(ctx, env.Store, env.Reg, cat)...)
	out := vscode.VSCodeModels(checks, cat, verified, holds, resolveVSCodeProxyAddr(ctx), time.Now().UTC())
	return verb.WriteJSONExit(streams, out)
}

func resolveVSCodeProxyAddr(ctx context.Context) string {
	life := &daemon.Lifecycle{StateDir: paths.StateDir()}
	if st, err := life.Status(ctx); err == nil && st.Healthy && st.Health != nil && st.Health.Addr != "" {
		return st.Health.Addr
	}
	return gateway.DefaultProxyAddr
}

func stageVSCodeDatabricksExtension(ctx context.Context, apply bool) (*vscode.ExtensionResult, []vscode.ExtensionHealth, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, err
	}
	expected, err := vscode.ExpectedExtensions(paths.ConfigDir(), paths.StateDir())
	if err != nil {
		return nil, nil, err
	}
	if !apply {
		health, err := vscode.InspectExtensions(home, expected)
		return previewDatabricksExtension(ctx, expected), health, err
	}
	ext, err := applyVSCodeExtensions(ctx, home)
	if err != nil {
		return ext, nil, err
	}
	expected, err = vscode.ExpectedExtensions(paths.ConfigDir(), paths.StateDir())
	if err != nil {
		return ext, nil, err
	}
	health, err := vscode.RepairExtensions(home, expected)
	return ext, health, err
}

func previewDatabricksExtension(ctx context.Context, expected []vscode.ExtensionResult) *vscode.ExtensionResult {
	for _, exp := range expected {
		if strings.Contains(exp.ID, "databricks-models") {
			res := exp
			res.Profiles, res.Labels = readyDatabricksVSCodeProfiles(ctx)
			return &res
		}
	}
	return nil
}

func applyVSCodeExtensions(ctx context.Context, home string) (*vscode.ExtensionResult, error) {
	srcDir := filepath.Join(paths.ConfigDir(), "vscode", "databricks-models")
	var out *vscode.ExtensionResult
	if _, err := os.Stat(filepath.Join(srcDir, "package.json")); err == nil {
		profiles, labels := readyDatabricksVSCodeProfiles(ctx)
		stageDir := filepath.Join(paths.StateDir(), "harness", "vscode", "databricks-models")
		res, err := vscode.StageExtensionWithLabels(srcDir, stageDir, profiles, labels)
		if err != nil {
			return nil, err
		}
		linked, err := vscode.LinkExtension(home, stageDir, res.ID)
		if err != nil {
			return &res, err
		}
		res.Linked = linked
		out = &res
	}
	for _, name := range []string{"agents-view", "claude-code-agents"} {
		src := filepath.Join(paths.ConfigDir(), "vscode", name)
		if _, statErr := os.Stat(filepath.Join(src, "package.json")); statErr != nil {
			continue
		}
		if srcRes, linkErr := vscode.LinkSourceExtension(home, src); linkErr == nil && out != nil {
			out.Linked = append(out.Linked, srcRes.Linked...)
		}
	}
	return out, nil
}

func readyDatabricksVSCodeProfiles(ctx context.Context) ([]string, map[string]string) {
	env, err := openDbxEnv(ctx)
	if err != nil {
		return nil, nil
	}
	defer env.Close()
	report, err := buildDatabricksReport(ctx, env, false)
	if err != nil {
		return nil, nil
	}
	cat, _ := gateway.LoadModelCatalog(env.Store)
	checks := append(gateway.UltraVSCodeChecks(ctx, env.Store, env.Reg, cat), report.Checks...)
	checks = append(checks, gateway.AIGatewayVSCodeChecks(ctx, env.Reg, report.Checks)...)
	checks = append(checks, gateway.GoogleVSCodeChecks(ctx, env.Store, env.Reg, cat)...)
	var out []string
	labels := map[string]string{}
	for _, ch := range vscode.VSCodeTabChecks(checks, cat) {
		p := string(ch.Profile)
		out = append(out, p)
		labels[p] = vscode.ProfileCheckTabLabel(ch)
	}
	return out, labels
}
