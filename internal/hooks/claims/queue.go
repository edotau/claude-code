package claims

import (
	"context"
	"fmt"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// The JSON lane queue is distinct from refs.QueuePrefix, which names typed land-queue commit refs.
const queuePrefix = "refs/lanes-queue/"

func (h *handler) queue(ctx context.Context, in event.HookInput) string {
	cwd := in.CWD
	if cwd == "" {
		cwd = h.root
	}
	root, err := paths.RepoRoot(cwd)
	if err != nil {
		return fmt.Sprintf("Lane queue advisory: repository lookup unavailable: %v; work may continue.", err)
	}
	queued, err := refs.ListRefs(ctx, root, queuePrefix)
	if err != nil {
		return fmt.Sprintf("Lane queue advisory: count unavailable: %v; work may continue.", err)
	}
	if len(queued) == 0 {
		return ""
	}
	return fmt.Sprintf("Lane queue advisory: %d queued lane(s); work may continue.", len(queued))
}
