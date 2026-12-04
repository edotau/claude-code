package claims

import (
	"context"
	"fmt"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Lanes queue under the JSON lane queue or as typed land-queue commit refs; both count.
var queuePrefixes = []string{"refs/lanes-queue/", refs.QueuePrefix}

func (h *handler) queue(ctx context.Context, in event.HookInput) string {
	cwd := in.CWD
	if cwd == "" {
		cwd = h.root
	}
	root, err := paths.RepoRoot(cwd)
	if err != nil {
		return fmt.Sprintf("Lane queue advisory: repository lookup unavailable: %v; work may continue.", err)
	}
	queued, err := refs.ListRefsAny(ctx, root, queuePrefixes...)
	if err != nil {
		return fmt.Sprintf("Lane queue advisory: count unavailable: %v; work may continue.", err)
	}
	count := len(queued)
	if count == 0 {
		return ""
	}
	return fmt.Sprintf("Lane queue advisory: %d queued lane(s); work may continue.", count)
}
