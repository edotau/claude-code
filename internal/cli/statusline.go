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
	cols := fs.Int("cols", 0, "column budget for --compact (default: $COLUMNS, else 120)")
	compact := fs.Bool("compact", false, "the one-line model, context, spend and proxy layout")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code statusline [--compact [--cols N]] < input.json"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "statusline", pos, "text"); code != -1 {
		return code
	}
	// A malformed payload still renders a line; the statusline must never fail the host UI.
	in, err := statusline.DecodeInput(streams.In)
	if err != nil {
		in = statusline.Input{}
	}
	// Claude Code reads the statusline through a pipe, so colour stays on unless NO_COLOR is set.
	line := statusline.RenderGradient(in, os.Getenv("NO_COLOR") == "")
	if *compact {
		state := statusline.Read(ctx, paths.StateDir())
		line = statusline.RenderWithTheme(in, state, statusline.ResolveColumns(*cols), ansi.ThemeFor(streams.Out))
	}
	if _, err := io.WriteString(streams.Out, line); err != nil {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}
