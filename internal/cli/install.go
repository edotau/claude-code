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
	"github.com/edotau/claude-code/internal/platform/fsx"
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

// formatInstallText prints a compact status summary and changed/failed rows (all rows with --verbose or --dry-run).
func formatInstallText(w io.Writer, steps []install.Step, a installArgs) {
	base := installBase(steps)
	head := "install " + base
	if a.opts.Force {
		head += " (force)"
	}
	if a.dryRun {
		head += " (dry run)"
	}
	fmt.Fprintf(w, "%s: %s\n", head, summarizeInstallSteps(steps))
	rows := installRows(steps, base)
	if !a.verbose && !a.dryRun {
		rows = filterActiveInstallRows(rows)
	}
	width := 0
	for _, r := range rows {
		width = max(width, len(r.label))
	}
	for _, r := range rows {
		writeInstallRow(w, r, base, width)
	}
}

func summarizeInstallSteps(steps []install.Step) string {
	var changed, unchanged, kept, skipped, failed int
	var total time.Duration
	for _, s := range steps {
		total += s.Duration
		switch s.Status {
		case install.Installed, install.Replaced, install.Install, install.Replace:
			changed++
		case install.Unchanged:
			unchanged++
		case install.Kept, install.Keep:
			kept++
		case install.Skipped:
			skipped++
		case install.Failed:
			failed++
		}
	}
	var parts []string
	for _, kv := range []struct {
		n int
		k string
	}{{changed, "changed"}, {unchanged, "unchanged"}, {kept, "kept"}, {skipped, "skipped"}, {failed, "failed"}} {
		if kv.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", kv.n, kv.k))
		}
	}
	if total >= time.Millisecond {
		parts = append(parts, total.Round(time.Millisecond).String())
	}
	verdict := "ok"
	if failed > 0 {
		verdict = "FAILED"
	}
	return fmt.Sprintf("%s (%s)", verdict, strings.Join(parts, ", "))
}

func filterActiveInstallRows(rows []installRow) []installRow {
	var out []installRow
	for _, r := range rows {
		switch r.step.Status {
		case install.Unchanged, install.Kept, install.Keep, install.Skipped:
			continue
		default:
			out = append(out, r)
		}
	}
	return out
}

func writeInstallRow(w io.Writer, r installRow, base string, width int) {
	line := fmt.Sprintf("  %-9s  %-*s", r.step.Status, width, r.label)
	if r.step.Duration >= time.Millisecond {
		line += "  " + r.step.Duration.Round(time.Millisecond).String()
	}
	line = strings.TrimRight(line, " ")
	note := strings.ReplaceAll(r.step.Reason, base+string(filepath.Separator), "")
	switch {
	case note == "":
	case len(line)+2+len(note) <= 80:
		line += "  " + note
	default:
		line += "\n             " + note
	}
	fmt.Fprintln(w, line)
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

const geminiRulesHeader = "<!-- GENERATED by claude-code agents sync — edit ~/.claude/CLAUDE.md, then re-run. -->\n\n" +
	"Paths below are relative to `~/.claude`. Read deeper rules on demand from `~/.claude/rules/`\n" +
	"(`principles.md`, `quality.md`, `rtk.md`, `standing-requirements.md`, `testing-guidelines.md`).\n\n" +
	"- **Peer messages:** at turn start/end run `claude-code agents msg --from <agent>`; reply with\n" +
	"  `claude-code agents msg @<sender> \"<text>\" --from <agent>`.\n" +
	"- **Shell output (`rtk`):** prefix model-read shell commands (`git`, `gh`, `go`, `rg`, `find`, `ls`, `make`,\n" +
	"  `curl`, `stat`, `jq`) with `rtk`; keep `claude-code`, `git grep`, and `gofmt -l` bare.\n\n"

// syncGeminiRules projects the rebuilt CLAUDE.md into ~/.gemini/GEMINI.md when ~/.gemini exists.
func syncGeminiRules(root string, dryRun bool) *install.Step {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	geminiDir := filepath.Join(home, ".gemini")
	if info, err := os.Stat(geminiDir); err != nil || !info.IsDir() {
		return nil
	}
	src, err := os.ReadFile(filepath.Join(root, "CLAUDE.md"))
	if err != nil {
		return &install.Step{Name: "gemini-rules", Path: filepath.Join(geminiDir, "GEMINI.md"), Status: install.Failed, Reason: err.Error()}
	}
	dst := filepath.Join(geminiDir, "GEMINI.md")
	want := geminiRulesHeader + string(src)
	prev, readErr := os.ReadFile(dst)
	if readErr == nil && string(prev) == want {
		return &install.Step{Name: "gemini-rules", Path: dst, Status: install.Unchanged}
	}
	reason := fmt.Sprintf("%d -> %d bytes", len(prev), len(want))
	if dryRun {
		return &install.Step{Name: "gemini-rules", Path: dst, Status: install.Replace, Reason: reason}
	}
	if err := fsx.WriteAtomic(dst, []byte(want), 0o644); err != nil {
		return &install.Step{Name: "gemini-rules", Path: dst, Status: install.Failed, Reason: err.Error()}
	}
	return &install.Step{Name: "gemini-rules", Path: dst, Status: install.Replaced, Reason: reason}
}
