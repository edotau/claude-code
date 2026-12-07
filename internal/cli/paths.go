package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

// NewPathsVerb returns the top-level "paths" verb.
func NewPathsVerb() verb.Verb {
	return verb.FromSpec("resolve repository, plans, and drafts paths", pathsSpec)
}

func pathsSpec() verb.Spec {
	return verb.Spec{
		Name:       "paths",
		ValueFlags: []string{"plans-dir", "drafts-dir", "root", "format"},
		Commands: []verb.Command{
			{Name: "plans", Group: "PLANS", Summary: "print resolved plans and drafts directories and their source",
				Run: func(_ context.Context, a []string, s verb.IO) int { return runPathsPlans(a, s) }},
		},
	}
}

func runPathsPlans(args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("paths plans", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var flagPlans, flagDrafts, flagRoot, format string
	fs.StringVar(&flagPlans, "plans-dir", "", "override plans directory")
	fs.StringVar(&flagDrafts, "drafts-dir", "", "override plan drafts directory")
	fs.StringVar(&flagRoot, "root", "", "repository root directory")
	fs.StringVar(&format, "format", "text", "output format (text|json)")

	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code paths plans: unexpected arguments: %v\n", pos)
		return verb.ExitUsage
	}
	if format != "text" && format != "json" {
		fmt.Fprintf(streams.Err, "claude-code paths plans: invalid --format %q (want text|json)\n", format)
		return verb.ExitUsage
	}

	repoRoot := paths.RepoRootOrDir(flagRoot)
	resolved := paths.ResolvePlans(repoRoot, flagPlans, flagDrafts, nil)
	if format == "json" {
		if err := verb.WriteJSON(streams.Out, resolved); err != nil {
			fmt.Fprintf(streams.Err, "claude-code paths plans: %v\n", err)
			return verb.ExitRuntime
		}
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Out, "plans:  %s (%s)\n", resolved.Plans, resolved.PlansSource)
	fmt.Fprintf(streams.Out, "drafts: %s (%s)\n", resolved.Drafts, resolved.DraftsSource)
	return verb.ExitOK
}
