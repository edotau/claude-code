package vscode

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func reportMerge(label, dest string, result mergeResult) {
	switch {
	case !result.Changed:
		fmt.Printf("claude-code: vscode %s in sync %s\n", label, dest)
	case result.Backup == "":
		fmt.Printf("claude-code: vscode merged %s -> %s\n", label, dest)
	default:
		fmt.Printf("claude-code: vscode merged %s -> %s (backup %s)\n", label, dest, result.Backup)
	}
}

// Run is `configure vscode`: merges the settings and keybindings templates and links the extension.
func Run(args []string) int {
	fs := helptext.NewFlagSet("configure vscode", helptext.Page{Usage: "claude-code configure vscode [flags]",
		About: "Merge embedded templates into VS Code's settings.json and keybindings,\n" +
			"for the default profile and every named profile with its own settings.\n" +
			"settings.json is the User scope, which Settings Sync syncs; under\n" +
			"~/.vscode-server it is the Machine scope, which Settings Sync skips.\n" +
			"Skip keybindings on headless boxes with only ~/.vscode-server.\n" +
			"Link the Databricks models extension into the extensions directory.\n" +
			"Probe each Databricks profile with no saved probe, so its models list."})
	check := fs.Bool("check", false, "report drift without writing; exit 1 on drift")
	dryRun := fs.Bool("dry-run", false, "preview the merge, no write")
	models := fs.Bool("models", false, "print Databricks chat models as JSON; writes nothing")
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if *models {
		if *check || *dryRun || fs.NArg() > 0 {
			return helptext.Fail("configure vscode: --models takes no other flag or argument")
		}
		if err := printModels(os.Stdout); err != nil {
			return helptext.Fail("vscode: %v", err)
		}
		return 0
	}
	if fs.NArg() > 0 { // a stray argument must not fall through to a merge
		return helptext.Fail("configure vscode: unexpected argument %q", fs.Arg(0))
	}
	return syncAndProbe(*check, *dryRun)
}

// syncAndProbe is the live merge plus, on a clean apply, probes for profiles with no saved probe.
func syncAndProbe(check, dryRun bool) int {
	code := vscodeSync(syncOptions{}, check, dryRun)
	if code == 0 && !check && !dryRun {
		probeUnchecked(context.Background())
	}
	return code
}

// vscodeSync runs the merge and reports it: drift check (exit 1 on drift), dry-run preview, or apply.
func vscodeSync(o syncOptions, check, dryRun bool) int {
	if check && dryRun {
		fmt.Fprintln(os.Stderr, "claude-code: configure vscode --check and --dry-run are mutually exclusive")
		return 2
	}
	o.Check = check || dryRun
	code := 0
	for _, run := range append([]syncOptions{o}, profileRuns(o)...) {
		out, err := syncAll(run)
		if err != nil {
			return helptext.Fail("vscode: %v", err)
		}
		code = max(code, vscodeReport{out}.emit(check, dryRun))
	}
	return code
}

// profileRuns is one run per named VS Code profile that has its own settings.json; none for an explicit dest.
func profileRuns(o syncOptions) []syncOptions {
	user, err := paths.VSCodeSettings()
	if o.Dest != "" || err != nil {
		return nil
	}
	dests, _ := filepath.Glob(filepath.Join(filepath.Dir(user), "profiles", "*", "settings.json"))
	runs := make([]syncOptions, 0, len(dests))
	for _, d := range dests {
		run := o
		run.Dest = d
		runs = append(runs, run)
	}
	return runs
}

// emit reports one run in the asked mode; only --check returns nonzero, on drift.
func (o vscodeReport) emit(check, dryRun bool) int {
	switch {
	case check:
		return o.check()
	case dryRun:
		o.dryRun()
	default:
		o.apply()
	}
	return 0
}

// vscodeReport formats one sync run's outcome.
type vscodeReport struct{ outcome }

// check prints DRIFT lines and returns 1 when anything would change, else reports in-sync and returns 0.
func (o vscodeReport) check() int {
	drift := false
	if o.Result.Changed {
		fmt.Fprintf(os.Stderr, "claude-code: vscode DRIFT %s\n", o.DestPath)
		drift = true
	}
	if !o.Skip && o.KbResult.Changed {
		fmt.Fprintf(os.Stderr, "claude-code: vscode DRIFT %s\n", o.KbDestPath)
		drift = true
	}
	for _, r := range o.ExtResults {
		if o.ExtNote == "" && r.Changed {
			fmt.Fprintf(os.Stderr, "claude-code: vscode DRIFT %s\n", r.Target)
			drift = true
		}
	}
	if drift {
		return 1
	}
	o.apply()
	return 0
}

func (o vscodeReport) dryRun() {
	defer o.reportExtension(reportDryRun)
	reportDryRun("template", o.DestPath, o.Result.Changed)
	reportSkip("keybindings", o.Skip, o.Note, func() { reportDryRun("keybindings template", o.KbDestPath, o.KbResult.Changed) })
}

func (o vscodeReport) apply() {
	defer o.reportExtension(reportLinked)
	reportMerge("template", o.DestPath, o.Result)
	reportSkip("keybindings", o.Skip, o.Note, func() { reportMerge("keybindings template", o.KbDestPath, o.KbResult) })
}

// reportExtension prints the extension link line, or why it was skipped.
func (o vscodeReport) reportExtension(report func(label, dest string, changed bool)) {
	if o.ExtNote != "" {
		fmt.Printf("claude-code: vscode extension skipped: %s\n", o.ExtNote)
		return
	}
	for _, r := range o.ExtResults {
		report("extension "+r.Name, r.Target, r.Changed)
	}
}

// reportLinked is reportDryRun's apply-time twin: it says "linked" when the symlink changed.
func reportLinked(label, dest string, changed bool) {
	if changed {
		fmt.Printf("claude-code: vscode linked %s -> %s\n", label, dest)
		return
	}
	fmt.Printf("claude-code: vscode %s in sync %s\n", label, dest)
}

// reportSkip prints label's skip note, or calls report when that part ran.
func reportSkip(label string, skip bool, note string, report func()) {
	if skip {
		fmt.Printf("claude-code: vscode %s skipped: %s\n", label, note)
		return
	}
	report()
}

func reportDryRun(label, dest string, changed bool) {
	if changed {
		fmt.Printf("claude-code: vscode would merge %s -> %s\n", label, dest)
	} else {
		fmt.Printf("claude-code: vscode %s in sync %s\n", label, dest)
	}
}

// Spec is the completion node for `configure vscode`.
func Spec() *helptext.Node {
	return &helptext.Node{Flags: []helptext.Flag{helptext.BoolFlag("check"), helptext.BoolFlag("dry-run"), helptext.BoolFlag("models")}}
}
