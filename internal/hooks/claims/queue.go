package claims

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// Lanes queue under the JSON lane queue or as typed land-queue commit refs; both count.
var queuePrefixes = []string{"refs/lanes-queue/", gitx.QueuePrefix}

func (h *handler) queue(ctx context.Context, in event.HookInput) string {
	cwd := in.CWD
	if cwd == "" {
		cwd = h.root
	}
	root, err := h.resolveRepoRoot(cwd)
	if errors.Is(err, fs.ErrNotExist) && h.root != "" && h.root != cwd {
		root, err = h.resolveRepoRoot(h.root)
	}
	if errors.Is(err, paths.ErrNoRepo) || errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("Lane queue advisory: repository lookup unavailable: %v; work may continue.", err)
	}
	queued, err := gitx.ListRefsAny(ctx, root, queuePrefixes...)
	if err != nil {
		return fmt.Sprintf("Lane queue advisory: count unavailable: %v; work may continue.", err)
	}
	count := len(queued)
	if count == 0 {
		return ""
	}
	return fmt.Sprintf("Lane queue advisory: %d queued lane(s); work may continue.", count)
}

func (h *handler) resolveRepoRoot(cwd string) (string, error) {
	if cwd != "" {
		h.mu.Lock()
		if h.repoCWD == cwd && h.repoRoot != "" {
			root := h.repoRoot
			h.mu.Unlock()
			return root, nil
		}
		h.mu.Unlock()
	}
	root, err := paths.RepoRoot(cwd)
	if err == nil && cwd != "" {
		h.mu.Lock()
		h.repoCWD, h.repoRoot = cwd, root
		h.mu.Unlock()
	}
	return root, err
}
