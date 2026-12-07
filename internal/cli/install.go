package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

// NewInstallVerb returns the top-level "install" verb: build, install the binaries, seed settings, link.
func NewInstallVerb() verb.Verb {
	return verb.Verb{
		Name:    "install",
		Summary: "build and install the binaries, seed settings, create links",
		Run:     runInstall,
	}
}

const installLine = "claude-code install [flags]"

// linkFlag collects --link PATH=TARGET pairs; the caller, not the package, decides which links exist.
type linkFlag []install.Link

func (f *linkFlag) String() string { return fmt.Sprint(*f) }

func (f *linkFlag) Set(raw string) error {
	path, target, ok := strings.Cut(raw, "=")
	if !ok || path == "" || target == "" {
		return fmt.Errorf("want PATH=TARGET, got %q", raw)
	}
	*f = append(*f, install.Link{Path: path, Target: target})
	return nil
}

type installArgs struct {
	opts      install.Options
	links     linkFlag
	dryRun    bool
	linksOnly bool
	verbose   bool
	format    string
}

func newInstallFlagSet(a *installArgs) *flag.FlagSet {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&a.dryRun, "dry-run", false, "print the plan, change nothing")
	fs.StringVar(&a.opts.BinDir, "bin-dir", "", "directory receiving the binaries (default ~/.local/bin)")
	fs.BoolVar(&a.opts.Replace, "replace", false, "replace targets that belong to another install")
	fs.BoolVar(&a.opts.Force, "force", false, "rebuild and rewrite everything, settings.json too (backup kept)")
	fs.StringVar(&a.opts.Root, "root", "", "repository to install (default: the current checkout)")
	fs.StringVar(&a.opts.ConfigDir, "config-dir", "", "directory receiving a starter settings.json")
	fs.StringVar(&a.opts.CodesignID, "codesign", "", "macOS signing identity (empty skips signing)")
	fs.Var(&a.links, "link", "symlink to create, PATH=TARGET (repeatable)")
	fs.BoolVar(&a.linksOnly, "links-only", false, "plan or apply only the --link entries")
	fs.BoolVar(&a.verbose, "verbose", false, "list unchanged, skipped and kept steps")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	return fs
}

// fillInstallDefaults resolves the checkout, bin and config directories the flags left empty.
func fillInstallDefaults(a *installArgs) error {
	a.opts.Links = a.links
	if a.opts.Root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		root, err := paths.RepoRoot(cwd)
		if err != nil {
			return fmt.Errorf("not inside a checkout (pass --root): %w", err)
		}
		a.opts.Root = root
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if a.opts.BinDir == "" {
		a.opts.BinDir = filepath.Join(home, ".local", "bin")
	}
	if a.opts.ConfigDir == "" {
		a.opts.ConfigDir = paths.ConfigDir()
	}
	a.opts.BackupDir = filepath.Join(a.opts.ConfigDir, "state", "backups", "settings")
	if a.opts.ConfigDir == filepath.Join(home, ".claude") {
		a.opts.GeminiHooksPath = filepath.Join(home, ".gemini", "config", "hooks.json")
	}
	return nil
}

func runInstall(ctx context.Context, args []string, streams verb.IO) int {
	var a installArgs
	pos, code := verb.ParseFlags(newInstallFlagSet(&a), args, streams, verb.UsageLine(installLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "install", pos, a.format); code != -1 {
		return code
	}
	if err := fillInstallDefaults(&a); err != nil {
		return verb.FailRuntime(streams, "install", err)
	}
	steps := installSteps(ctx, a)
	exit := verb.ExitOK
	for _, s := range steps {
		if s.Status == install.Failed {
			exit = verb.ExitRuntime
		}
	}
	if a.format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, verb.NonNilSlice(steps)); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return exit
	}
	formatInstallText(streams.Out, steps, a)
	return exit
}

func installSteps(ctx context.Context, a installArgs) []install.Step {
	switch {
	case a.linksOnly && a.dryRun:
		return install.PlanLinks(a.opts.Root, a.opts.Links, a.opts.Replace)
	case a.linksOnly:
		return install.ApplyLinks(ctx, a.opts.Root, a.opts.Links, a.opts.Replace)
	case a.dryRun:
		return install.Plan(a.opts)
	}
	return install.Apply(ctx, a.opts)
}

// formatInstallText prints a compact status summary and changed/failed rows (all rows with --verbose or --dry-run).
func formatInstallText(w io.Writer, steps []install.Step, a installArgs) {
	base := install.Base(steps)
	head := "install " + base
	if a.opts.Force {
		head += " (force)"
	}
	if a.dryRun {
		head += " (dry run)"
	}
	fmt.Fprintf(w, "%s: %s\n", head, install.SummarizeSteps(steps))
	rows := install.Rows(steps, base)
	if !a.verbose && !a.dryRun {
		rows = install.FilterActiveRows(rows)
	}
	width := 0
	for _, r := range rows {
		width = max(width, len(r.Label))
	}
	for _, r := range rows {
		install.WriteRow(w, r, base, width)
	}
}

const agentsSyncLine = "claude-code agents sync [--dry-run] [--replace] [--format text|json]"

// runAgentsSync links each skill directory of the config checkout into ~/.agents/skills, which every vendor reads.
func runAgentsSync(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "print the planned links, change nothing")
	replace := fs.Bool("replace", false, "replace links that belong to another install")
	verbose := fs.Bool("verbose", false, "list unchanged and kept skill symlinks")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsSyncLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents sync", pos, *format); code != -1 {
		return code
	}
	root := paths.ConfigDir()
	links, err := install.SkillLinks(root)
	if err != nil {
		return verb.FailRuntime(streams, "agents sync", err)
	}
	steps := install.PlanLinks(root, links, *replace)
	if !*dryRun {
		steps = install.ApplyLinks(ctx, root, links, *replace)
	}
	if step := install.SyncGeminiRules(root, *dryRun); step != nil {
		steps = append(steps, *step)
	}
	exit := verb.ExitOK
	for _, s := range steps {
		if s.Status == install.Failed {
			exit = verb.ExitRuntime
		}
	}
	if *format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, verb.NonNilSlice(steps)); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return exit
	}
	formatInstallText(streams.Out, steps, installArgs{dryRun: *dryRun, verbose: *verbose})
	return exit
}
