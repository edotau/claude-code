package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/ops/desktop"
	"github.com/edotau/claude-code/internal/ops/vscode"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// NewConfigureVerb returns the top-level "configure" verb for settings upkeep and editor/desktop config.
func NewConfigureVerb() Verb {
	return Verb{
		Name:    "configure",
		Summary: "format, back up and restore settings; VS Code and Desktop config",
		Run:     runConfigure,
	}
}

var configureValueFlags = []string{"path", "format", "picker-key", "vault", "dir"}

func runConfigure(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "configure",
		valueFlags: configureValueFlags,
		subs: map[string]subVerbHandler{
			"fmt":     runConfigureFmt,
			"show":    runConfigureShow,
			"backup":  runConfigureBackup,
			"restore": runConfigureRestore,
			"vscode":  runConfigureVSCode,
			"desktop": runConfigureDesktop,
			"theme":   runConfigureTheme,
		},
		usage: printConfigureUsage,
	})
}

func printConfigureUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code configure <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  fmt [--path F]           reformat settings.json (whitespace only)")
	fmt.Fprintln(w, "  show                     list stored vault overlays and their sizes")
	fmt.Fprintln(w, "  backup [--path F]        snapshot settings.json into the vault")
	fmt.Fprintln(w, "  restore [<id>] [--path F] list snapshots, or restore one")
	fmt.Fprintln(w, "  vscode [--picker-key K] [--apply]")
	fmt.Fprintln(w, "                           locate VS Code settings; plan or write the model picker")
	fmt.Fprintln(w, "  desktop                  list Claude Desktop MCP servers (names only)")
	fmt.Fprintln(w, "  theme [apply] [--dry-run] [--dir D]")
	fmt.Fprintln(w, "                           plan or apply theme files to local tool configs")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags: [--format text|json]")
}

// configureArgs holds the flags the configure subcommands share.
type configureArgs struct {
	name      string
	path      string
	format    string
	pickerKey string
	apply     bool
}

// parseConfigure parses the shared flags; code is -1 when the caller should continue.
func parseConfigure(name string, args []string, streams IO) (configureArgs, []string, int) {
	fs := flag.NewFlagSet("configure "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a := configureArgs{name: name}
	fs.StringVar(&a.path, "path", filepath.Join(paths.ConfigDir(), "settings.json"), "settings file")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.StringVar(&a.pickerKey, "picker-key", "", "VS Code setting that holds the model picker")
	fs.BoolVar(&a.apply, "apply", false, "write the planned VS Code edits")
	pos, code := parseFlags(fs, args, streams, printConfigureUsage)
	if code != -1 {
		return a, nil, code
	}
	if a.format != "text" && a.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code configure %s: invalid --format %q (want text|json)\n", name, a.format)
		return a, nil, ExitUsage
	}
	return a, pos, -1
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
	res, err := configure.Format(a.path)
	if err != nil {
		return failRuntime(streams, "configure fmt", err)
	}
	if a.format == "json" {
		return writeJSONExit(streams, res)
	}
	fmt.Fprintf(streams.Out, "changed: %t  bytes: %d -> %d  %s\n", res.Changed, res.BeforeBytes, res.AfterBytes, a.path)
	return ExitOK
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
	return withEditor(ctx, streams, a,
		func(e *configure.Editor) (configure.BackupInfo, error) { return e.Backup(a.path) },
		func(w io.Writer, b configure.BackupInfo) {
			fmt.Fprintf(w, "backup: %s  bytes: %d  %s\n", b.ID, b.Bytes, a.path)
		})
}

func runConfigureRestore(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("restore", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) > 1 {
		printConfigureUsage(streams.Err)
		return ExitUsage
	}
	if len(pos) == 0 {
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
	return withEditor(ctx, streams, a,
		func(e *configure.Editor) (configure.RestoreResult, error) { return e.Restore(a.path, pos[0]) },
		func(w io.Writer, r configure.RestoreResult) {
			fmt.Fprintf(w, "restored: %s  changed: %t  previous saved as: %s\n", r.RestoredID, r.Changed, r.Previous.ID)
		})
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
}

func runConfigureVSCode(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("vscode", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) > 0 || (a.apply && a.pickerKey == "") {
		fmt.Fprintln(streams.Err, "Usage: claude-code configure vscode [--picker-key K [--apply]] [--format text|json]")
		return ExitUsage
	}
	targets, err := vscodeTargets(ctx, a)
	if err != nil {
		return failRuntime(streams, "configure vscode", err)
	}
	exit := ExitOK
	for _, t := range targets {
		if t.Error != "" {
			exit = ExitRuntime
		}
	}
	if a.format == "json" {
		if jsonCode := writeJSONExit(streams, targets); jsonCode != ExitOK {
			return jsonCode
		}
		return exit
	}
	formatVSCodeText(streams.Out, targets)
	return exit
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
		t.Backup = applied.Backup.Path
	}
	return t
}

func formatVSCodeText(w io.Writer, targets []vscodeTarget) {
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
}

type desktopReport struct {
	Location desktop.Location `json:"location"`
	Servers  []desktop.Server `json:"servers"`
}

func runConfigureDesktop(_ context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("desktop", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure desktop", pos, a.format); code != -1 {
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
	if a.format == "json" {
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

func runConfigureTheme(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("configure theme", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := filepath.Join(paths.ConfigDir(), "theme")
	format := "text"
	dryRun, apply := false, false
	fs.StringVar(&dir, "dir", dir, "theme directory")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	fs.BoolVar(&dryRun, "dry-run", false, "plan edits without writing files")
	fs.BoolVar(&apply, "apply", false, "write planned theme edits")
	pos, code := parseFlags(fs, args, streams, printConfigureUsage)
	if code != -1 {
		return code
	}
	if len(pos) > 1 || (len(pos) == 1 && pos[0] != "apply") {
		fmt.Fprintf(streams.Err, "claude-code configure theme: unexpected arguments %q\n", pos)
		return ExitUsage
	}
	if len(pos) == 1 && pos[0] == "apply" {
		apply = true
	}
	if format != "text" && format != "json" {
		fmt.Fprintf(streams.Err, "claude-code configure theme: invalid --format %q (want text|json)\n", format)
		return ExitUsage
	}
	return execConfigureTheme(streams, dir, format, apply && !dryRun)
}

func execConfigureTheme(streams IO, dir, format string, write bool) int {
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
