package engine

import (
	"context"
	"fmt"

	"github.com/edotau/claude-code/internal/core/event"
)

// askHolder asks the Stop holder; a panic lets the stop through with a notice, as a failed handler never blocks.
func askHolder(ctx context.Context, h event.StopHolder, in event.HookInput) (out event.StopHold) {
	defer func() {
		if p := recover(); p != nil {
			out = event.StopHold{Notice: fmt.Sprintf("open items: holder panicked: %v", p)}
		}
	}()
	return h.Hold(ctx, in)
}
