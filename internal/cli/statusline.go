package cli

import (
	"context"
	"flag"
	"io"

	"github.com/edotau/claude-code/internal/ops/statusline"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// NewStatuslineVerb returns the "statusline" verb: Claude Code JSON on stdin, one rendered line on stdout.
func NewStatuslineVerb() Verb {
	return Verb{
		Name:    "statusline",
		Summary: "render the Claude Code statusline from stdin JSON (read-only)",
		Run:     runStatusline,
	}
}

func runStatusline(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("statusline", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cols := fs.Int("cols", 0, "column budget (default: $COLUMNS, else 120)")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code statusline [--cols N] < input.json"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "statusline", pos, "text"); code != -1 {
		return code
	}
	// A malformed payload still renders a line; the statusline must never fail the host UI.
	in, err := statusline.DecodeInput(streams.In)
	if err != nil {
		in = statusline.Input{}
	}
	state := statusline.Read(ctx, paths.StateDir())
	line := statusline.RenderWithTheme(in, state, statusline.ResolveColumns(*cols), ansi.ThemeFor(streams.Out))
	if _, err := io.WriteString(streams.Out, line); err != nil {
		return ExitRuntime
	}
	return ExitOK
}
