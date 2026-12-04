package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// NewInstallVerb returns the top-level "install" verb: build, install the binaries, seed settings, link.
func NewInstallVerb() Verb {
	return Verb{
		Name:    "install",
		Summary: "build and install the binaries, seed settings, create links",
		Run:     runInstall,
	}
}

const installLine = "claude-code install [--dry-run] [--force] [--bin-dir D] [--replace] [--root R]\n" +
	"       [--config-dir C] [--codesign ID] [--link PATH=TARGET]... [--links-only]\n" +
	"       [--format text|json]"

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

func runInstall(ctx context.Context, args []string, streams IO) int {
	var a installArgs
	pos, code := parseFlags(newInstallFlagSet(&a), args, streams, usageLine(installLine))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "install", pos, a.format); code != -1 {
		return code
	}
	if err := fillInstallDefaults(&a); err != nil {
		return failRuntime(streams, "install", err)
	}
	steps := installSteps(ctx, a)
	exit := ExitOK
	for _, s := range steps {
		if s.Status == install.Failed {
			exit = ExitRuntime
		}
	}
	if a.format == "json" {
		if jsonCode := writeJSONExit(streams, nonNilSlice(steps)); jsonCode != ExitOK {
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

// installRow is one printed line: steps of a kind that ended the same way in one directory share it.
type installRow struct {
	step  install.Step
	label string
}

// formatInstallText prints the shared directory once, then one row per outcome: status, paths below it, time, note.
func formatInstallText(w io.Writer, steps []install.Step, a installArgs) {
	base := installBase(steps)
	head := "install " + base
	if a.opts.Force {
		head += "  (force)"
	}
	if a.dryRun {
		head += "  (dry run: nothing was changed)"
	}
	fmt.Fprintln(w, head)
	rows, width := installRows(steps, base), 0
	for _, r := range rows {
		width = max(width, len(r.label))
	}
	for _, r := range rows {
		line := fmt.Sprintf("  %-9s  %-*s", r.step.Status, width, r.label)
		if r.step.Duration >= time.Millisecond {
			line += "  " + r.step.Duration.Round(time.Millisecond).String()
		}
		line = strings.TrimRight(line, " ")
		// A path in the note (a backup) is shown below the heading's directory, like the row's own path.
		note := strings.ReplaceAll(r.step.Reason, base+string(filepath.Separator), "")
		// A note is never cut (it may be an error or a backup path): past 80 columns it takes its own line.
		switch {
		case note == "":
		case len(line)+2+len(note) <= 80:
			line += "  " + note
		default:
			line += "\n             " + note
		}
		fmt.Fprintln(w, line)
	}
}

// installRows folds neighbours that say the same thing (kind, outcome, note, directory) into one row of names.
func installRows(steps []install.Step, base string) []installRow {
	var rows []installRow
	for _, s := range steps {
		if n := len(rows) - 1; n >= 0 && sameOutcome(rows[n].step, s) {
			rows[n].label += " " + filepath.Base(s.Path)
			rows[n].step.Duration += s.Duration
			continue
		}
		rows = append(rows, installRow{step: s, label: installLabel(s, base)})
	}
	return rows
}

func sameOutcome(a, b install.Step) bool {
	return a.Kind == b.Kind && a.Kind != install.KindLink && a.Status == b.Status && a.Status != install.Failed &&
		a.Reason == b.Reason && filepath.Dir(a.Path) == filepath.Dir(b.Path)
}

// installBase is the deepest directory holding every step's path, so rows need not repeat it.
func installBase(steps []install.Step) string {
	base := ""
	for _, s := range steps {
		if s.Path == "" {
			continue
		}
		dir := filepath.Dir(s.Path)
		if base == "" {
			base = dir
		}
		for base != dir && !strings.HasPrefix(dir, base+string(filepath.Separator)) {
			parent := filepath.Dir(base)
			if parent == base {
				break
			}
			base = parent
		}
	}
	return base
}

// installLabel names a step by its path below base; signing and links say what they are.
func installLabel(s install.Step, base string) string {
	label := s.Path
	if rel, err := filepath.Rel(base, s.Path); err == nil && base != "" && s.Path != "" {
		label = rel
	}
	switch s.Kind {
	case install.KindCodesign:
		return label + " (signature)"
	case install.KindLink:
		return label + " -> " + s.Target
	}
	if label == "" {
		return s.Name
	}
	return label
}
