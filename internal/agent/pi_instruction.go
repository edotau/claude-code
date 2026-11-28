package agent

import (
	"context"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentid"
)

func runIndexed(ctx context.Context, engine Engine, req RunOptions, sink wire.Sink, notify func(string)) (wire.Result, error) {
	if engine.Name() == agentid.Pi {
		block, err := instruction.Block(paths.ConfigDir(), req.WorkDir, req.Prompt)
		if err != nil {
			return wire.Result{Agent: agentid.Pi, Status: wire.StatusError, NotStarted: true}, err
		}
		req.Prompt += block
	}
	return Run(ctx, engine, req, sink, notify)
}
