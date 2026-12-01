package agent

import (
	"context"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func runIndexed(ctx context.Context, engine Engine, req RunOptions, sink wire.Sink, notify func(string)) (wire.Result, error) {
	block, err := instruction.GuidanceBlock(paths.ConfigDir(), req.WorkDir, req.Prompt)
	if err == nil && block == "" && !instruction.HasGuidance(req.Prompt) {
		block, err = instruction.Block(paths.ConfigDir(), req.WorkDir, req.Prompt)
	}
	if err != nil && notify != nil { // a missing index never stops a dispatch
		notify("instruction index skipped: " + err.Error())
	}
	req.Prompt += block
	return Run(ctx, engine, req, sink, notify)
}
