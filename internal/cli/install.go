package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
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
	fs.BoolVar(&a.opts.SkipBuild, "skip-build", false, "install prebuilt binaries from <root>/bin without rebuilding")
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
	if a.opts.ConfigDir == "" {
		a.opts.ConfigDir = paths.ConfigDir()
	}
	if a.opts.BinDir == "" {
		if cfgBin := filepath.Join(a.opts.ConfigDir, "bin"); regularFile(filepath.Join(cfgBin, "claude-code")) {
			a.opts.BinDir = cfgBin
		} else {
			a.opts.BinDir = filepath.Join(home, ".local", "bin")
		}
	}
	a.opts.BackupDir = filepath.Join(a.opts.ConfigDir, "state", "backups", "settings")
	a.opts.Plugins = install.TemplatePlugins()
	a.opts.SemanticTable = true
	if a.opts.ConfigDir == filepath.Join(home, ".claude") {
		a.opts.AgentHooks = agentHookFiles()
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
	if !a.linksOnly {
		if note := install.MatrixNote(ctx, a.opts.ConfigDir, time.Now()); note != "" {
			fmt.Fprintf(streams.Out, "note: %s\n", note)
		}
	}
	return exit
}

func installSteps(ctx context.Context, a installArgs) []install.Step {
	liveSync := !a.linksOnly && len(a.opts.AgentHooks) > 0
	if liveSync && len(a.opts.Links) == 0 {
		a.opts.Links, _ = install.SkillLinks(a.opts.Root)
	}
	var steps []install.Step
	switch {
	case a.linksOnly && a.dryRun:
		steps = install.PlanLinks(a.opts.Root, a.opts.Links, a.opts.Replace)
	case a.linksOnly:
		steps = install.ApplyLinks(ctx, a.opts.Root, a.opts.Links, a.opts.Replace)
	case a.dryRun:
		steps = install.Plan(a.opts)
	default:
		steps = install.Apply(ctx, a.opts)
	}
	if !a.linksOnly && !liveSync {
		bin := filepath.Join(a.opts.BinDir, "claude-code")
		if s := install.SyncDesktopShim(a.opts, a.opts.BinDir, bin, a.dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	if liveSync {
		steps = append(steps, install.SyncAgentHarnessWith(a.opts.Root, a.opts.BinDir, a.opts.BackupDir, "all", a.dryRun)...)
		steps = append(steps, syncDatabricksVendorSteps(ctx, "all", a.dryRun, false)...)
	}
	return steps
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

const agentsSyncLine = "claude-code agents sync [--agent all|codex|copilot|gemini|opencode|pi|qwen] [--dry-run] [--replace]" +
	" [--format text|json]"

// agentHookFiles lists the hook file each agent other than claude reads, A to Z; claude's is settings.json.
func agentHookFiles() []install.AgentHooks {
	codex, copilot, opencode := paths.CodexHome(), paths.CopilotHome(), paths.OpencodeConfigDir()
	gemini := filepath.Join(paths.GeminiDir(), "config")
	return []install.AgentHooks{
		{Agent: route.AgentCodex, Home: codex, Path: filepath.Join(codex, "hooks.json")},
		{Agent: route.AgentCopilot, Home: copilot, Path: filepath.Join(copilot, "hooks", "claude-code-harness.json")},
		{Agent: route.AgentGemini, Home: gemini, Path: filepath.Join(gemini, "hooks.json")},
		{Agent: route.AgentOpencode, Home: opencode, Path: filepath.Join(opencode, "plugins", "claude-code-harness.js")},
	}
}

// resolvedExecutableBinDir returns the running binary's real directory after resolving any ~/.local/bin symlink.
func resolvedExecutableBinDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil && resolved != "" {
		exe = resolved
	}
	return filepath.Dir(exe), nil
}

// installedHome is the checkout and binaries the agents' home files point at: the main ones, never a lane's.
func installedHome() (root, binDir string, err error) {
	root = paths.ConfigDir()
	if common, gitErr := paths.GitCommonDir(root); gitErr == nil && filepath.Base(common) == ".git" {
		root = filepath.Dir(common)
	}
	if bin := filepath.Join(root, "bin"); regularFile(filepath.Join(bin, ".hookd")) && regularFile(filepath.Join(bin, "claude-code")) {
		return root, bin, nil
	}
	binDir, err = resolvedExecutableBinDir()
	return root, binDir, err
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// agentHookSteps syncs the named agent's hook file, or every agent's for "all", to the hook binary beside this one.
func agentHookSteps(ctx context.Context, root, binDir, agent string, dryRun bool) ([]install.Step, error) {
	files := agentHookFiles()
	if agent != "all" {
		if agent == "pi" || agent == "qwen" {
			return nil, nil
		}
		files = slices.DeleteFunc(files, func(h install.AgentHooks) bool { return string(h.Agent) != agent })
		if len(files) == 0 {
			return nil, fmt.Errorf("invalid --agent %q (want all|codex|copilot|gemini|opencode|pi|qwen)", agent)
		}
	}
	opts := install.Options{
		Root:       root,
		BinDir:     binDir,
		BackupDir:  filepath.Join(root, "state", "backups", "settings"),
		AgentHooks: files,
	}
	if _, err := os.Stat(filepath.Join(opts.BinDir, ".hookd")); err != nil {
		return nil, fmt.Errorf("no hook binary in %s; run make install first: %w", binDir, err)
	}
	return install.SyncAgentHooks(ctx, opts, dryRun), nil
}

// runAgentsSync links each skill directory into ~/.agents/skills and syncs the other agents' hook files.
func runAgentsSync(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "print the planned links, change nothing")
	replace := fs.Bool("replace", false, "replace links that belong to another install")
	verbose := fs.Bool("verbose", false, "list unchanged and kept skill symlinks")
	format := fs.String("format", "text", "output format (text|json)")
	agent := fs.String("agent", "all", "agent whose hook file to sync (all|codex|copilot|gemini|opencode|pi|qwen)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsSyncLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents sync", pos, *format); code != -1 {
		return code
	}
	root, binDir, err := installedHome()
	if err != nil {
		return verb.FailRuntime(streams, "agents sync", err)
	}
	links, err := install.SkillLinks(root)
	if err != nil {
		return verb.FailRuntime(streams, "agents sync", err)
	}
	steps := install.PlanLinks(root, links, *replace)
	if !*dryRun {
		steps = install.ApplyLinks(ctx, root, links, *replace)
	}
	steps = append(steps, install.SyncAgentHarnessWith(root, binDir, filepath.Join(root, "state", "backups", "settings"), *agent, *dryRun)...)
	steps = append(steps, syncDatabricksVendorSteps(ctx, *agent, *dryRun, false)...)
	hooks, err := agentHookSteps(ctx, root, binDir, *agent, *dryRun)
	if err != nil {
		return verb.FailRuntime(streams, "agents sync", err)
	}
	steps = append(steps, hooks...)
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
