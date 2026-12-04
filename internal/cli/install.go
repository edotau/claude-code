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

const installLine = "claude-code install [--dry-run] [--bin-dir D] [--replace] [--root R]\n" +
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
	if a.opts.BinDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		a.opts.BinDir = filepath.Join(home, ".local", "bin")
	}
	if a.opts.ConfigDir == "" {
		a.opts.ConfigDir = paths.ConfigDir()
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
	formatInstallText(streams.Out, steps, a.dryRun)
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

func formatInstallText(w io.Writer, steps []install.Step, dryRun bool) {
	if dryRun {
		fmt.Fprintln(w, "dry run: nothing was changed")
	}
	for _, s := range steps {
		target := s.Path
		if target == "" {
			target = s.Name
		}
		line := fmt.Sprintf("%-9s %-10s %s", s.Kind, s.Status, target)
		if s.Duration > 0 {
			line += "  " + s.Duration.Round(time.Millisecond).String()
		}
		fmt.Fprintln(w, truncate80(line, 80))
		if s.Reason != "" {
			fmt.Fprintln(w, truncate80("          "+s.Reason, 80))
		}
	}
}
