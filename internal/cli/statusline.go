package cli

import (
	"context"
	"flag"
	"io"
	"os"

	"github.com/edotau/claude-code/internal/ops/statusline"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

// NewStatuslineVerb returns the "statusline" verb: Claude Code JSON on stdin, one rendered line on stdout.
func NewStatuslineVerb() verb.Verb {
	return verb.Verb{
		Name:    "statusline",
		Summary: "render the Claude Code statusline from stdin JSON (read-only)",
		Run:     runStatusline,
	}
}

func runStatusline(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("statusline", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cols := fs.Int("cols", 0, "column budget (default: $COLUMNS, else 120 in --compact)")
	compact := fs.Bool("compact", false, "the one-line model, context, spend and proxy layout")
	noGit := fs.Bool("no-git", false, "skip git diff stats for low-latency probes")
	format := fs.String("format", "text", "output format: text or json")
	usage := verb.UsageLine("claude-code statusline [--compact] [--cols N] [--no-git] [--format text|json] < input.json")
	pos, code := verb.ParseFlags(fs, args, streams, usage)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "statusline", pos, *format); code != -1 {
		return code
	}
	// A malformed payload still renders a line; the statusline must never fail the host UI.
	in, err := statusline.DecodeInput(streams.In)
	if err != nil {
		in = statusline.Input{}
	}
	if *format == "json" {
		if err := verb.WriteJSON(streams.Out, statusline.CollectSnapshot(in, !*noGit)); err != nil {
			return verb.ExitRuntime
		}
		return verb.ExitOK
	}
	line := statusline.RenderSnapshot(statusline.CollectSnapshot(in, !*noGit), os.Getenv("NO_COLOR") == "", *cols)
	if *compact {
		state := statusline.Read(ctx, paths.StateDir())
		line = statusline.RenderWithTheme(in, state, statusline.ResolveColumns(*cols), ansi.ThemeFor(streams.Out))
	}
	if _, err := io.WriteString(streams.Out, line); err != nil {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}
