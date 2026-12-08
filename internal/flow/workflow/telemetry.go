package workflow

import (
	"context"

	"github.com/edotau/claude-code/internal/observe/telemetry"
)

// BridgeEvents returns an OnEvent callback and cleanup function that map workflow StreamEvents into telemetry spans.
// Attach onEvent to Engine.OnEvent, SubWorkflowOptions.OnEvent, or WithEventEmitter, and defer closeFn().
func BridgeEvents(ctx context.Context, tracer telemetry.Tracer) (onEvent func(StreamEvent), closeFn func()) {
	bridge := telemetry.NewSpanBridge(ctx, tracer)
	onEvent = func(ev StreamEvent) {
		var inTok, outTok int64
		if ev.Usage != nil {
			inTok = ev.Usage.InputTokens
			outTok = ev.Usage.OutputTokens
		}
		bridge.Handle(telemetry.StageEvent{
			Kind:         string(ev.Kind),
			Workflow:     ev.Workflow,
			Stage:        ev.Stage,
			AgentType:    ev.AgentType,
			Runner:       ev.Runner,
			Model:        ev.Model,
			Path:         ev.Path,
			Depth:        ev.Depth,
			Iteration:    ev.Iteration,
			Status:       string(ev.Status),
			ElapsedMS:    ev.ElapsedMS,
			ToolName:     ev.ToolName,
			InputTokens:  inTok,
			OutputTokens: outTok,
			Error:        ev.Error,
			At:           ev.At,
		})
	}
	return onEvent, bridge.Close
}
