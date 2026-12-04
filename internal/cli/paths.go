package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// NewPathsVerb returns the top-level "paths" verb.
func NewPathsVerb() Verb {
	return Verb{
		Name:    "paths",
		Summary: "resolve repository, plans, and drafts paths",
		Run:     runPaths,
	}
}

func runPaths(_ context.Context, args []string, streams IO) int {
	sub, rest, help := extractSubcommand(args, []string{"plans-dir", "drafts-dir", "root", "format"})
	if sub == "" {
		if help {
			paintUsage(streams.Out, printPathsUsage)
			return ExitOK
		}
		paintUsage(streams.Err, printPathsUsage)
		return ExitUsage
	}
	if sub != "plans" {
		fmt.Fprintf(streams.Err, "claude-code paths: unknown subcommand %q\n\n", sub)
		paintUsage(streams.Err, printPathsUsage)
		return ExitUsage
	}
	return runPathsPlans(rest, streams)
}

func runPathsPlans(args []string, streams IO) int {
	fs := flag.NewFlagSet("paths plans", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var flagPlans, flagDrafts, flagRoot, format string
	fs.StringVar(&flagPlans, "plans-dir", "", "override plans directory")
	fs.StringVar(&flagDrafts, "drafts-dir", "", "override plan drafts directory")
	fs.StringVar(&flagRoot, "root", "", "repository root directory")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := parseFlags(fs, args, streams, printPathsPlansUsage)
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code paths plans: unexpected arguments: %v\n", pos)
		return ExitUsage
	}
	if format != "text" && format != "json" {
		fmt.Fprintf(streams.Err, "claude-code paths plans: invalid --format %q (want text|json)\n", format)
		return ExitUsage
	}

	repoRoot := resolveRepoRoot(flagRoot)
	resolved := paths.ResolvePlans(repoRoot, flagPlans, flagDrafts, nil)
	if format == "json" {
		if err := writeJSON(streams.Out, resolved); err != nil {
			fmt.Fprintf(streams.Err, "claude-code paths plans: %v\n", err)
			return ExitRuntime
		}
		return ExitOK
	}
	fmt.Fprintf(streams.Out, "plans:  %s (%s)\n", resolved.Plans, resolved.PlansSource)
	fmt.Fprintf(streams.Out, "drafts: %s (%s)\n", resolved.Drafts, resolved.DraftsSource)
	return ExitOK
}

// resolveRepoRoot finds the git root for dir, falling back to dir or cwd outside git.
func resolveRepoRoot(dir string) string {
	if root, err := paths.RepoRoot(dir); err == nil {
		return root
	}
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			return abs
		}
		return dir
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return "."
}

func parseFlags(fs *flag.FlagSet, args []string, streams IO, usage func(io.Writer)) ([]string, int) {
	reordered := reorderFlags(fs, args)
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			paintUsage(streams.Out, usage)
			return nil, ExitOK
		}
		fmt.Fprintf(streams.Err, "claude-code %s: %v\n\n", fs.Name(), err)
		paintUsage(streams.Err, usage)
		return nil, ExitUsage
	}
	return fs.Args(), -1
}

func printPathsUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code paths <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  plans        print resolved plans and drafts directories and their source")
}

func printPathsPlansUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code paths plans [--plans-dir <dir>] [--drafts-dir <dir>] [--root <dir>] [--format text|json]")
}
