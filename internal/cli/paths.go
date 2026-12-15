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
				Run: runPathsPlans},
		},
	}
}

func runPathsPlans(ctx context.Context, args []string, streams verb.IO) int {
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
	if code := verb.CheckTextJSON(streams, "paths plans", pos, format); code != -1 {
		return code
	}

	repoRoot := paths.RepoRootOrDir(flagRoot)
	resolved := resolvePlanPaths(ctx, repoRoot, flagPlans, flagDrafts)
	if format == "json" {
		return verb.WriteJSONExit(streams, resolved)
	}
	fmt.Fprintf(streams.Out, "plans:  %s (%s)\n", resolved.Plans, resolved.PlansSource)
	fmt.Fprintf(streams.Out, "drafts: %s (%s)\n", resolved.Drafts, resolved.DraftsSource)
	return verb.ExitOK
}
