package agent

import (
	"context"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func runIndexed(ctx context.Context, engine Engine, req RunOptions, sink wire.Sink, notify func(string)) (wire.Result, error) {
	updated, err := instruction.Attach(paths.ConfigDir(), req.WorkDir, req.Prompt)
	if err != nil && notify != nil { // a missing index never stops a dispatch
		notify("instruction index skipped: " + err.Error())
	} else if err == nil {
		req.Prompt = updated
	}
	return Run(ctx, engine, req, sink, notify)
}
