package remember

import (
	"context"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
)

// writeTools are the tool calls that change a file on disk.
var writeTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true}

// onWrite reindexes the bank and regenerates MEMORY.md after a tool edits a note under memory/; notes are never split.
func (h *handler) onWrite(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	if !writeTools[in.ToolName] {
		return allow(), nil
	}
	rel, ok := relUnder(h.opts.MemoryDir, toolPath(in))
	if !ok || !strings.HasSuffix(rel, ".md") || rel == bank.IndexFile {
		return allow(), nil
	}
	stats, wrote, err := h.reindex(ctx)
	if err != nil {
		return allow(), err
	}
	if stats.Changed+stats.Moved+stats.Removed == 0 && !wrote {
		return allow(), nil
	}
	msg := fmt.Sprintf("memory: reindexed %s (%d changed, %d moved, %d removed)", rel, stats.Changed, stats.Moved,
		stats.Removed)
	if wrote {
		msg += "; MEMORY.md regenerated"
	}
	return notify(msg), nil
}

// reindex opens the bank read-write, brings it in line with the files and rewrites MEMORY.md when it changed.
func (h *handler) reindex(ctx context.Context) (stats bank.ReindexStats, wrote bool, err error) {
	store, err := bank.Open(ctx, h.opts.MemoryDir, h.opts.DBPath)
	if err != nil {
		return stats, false, err
	}
	defer closeStore(store, &err)
	if stats, err = store.Reindex(ctx); err != nil {
		return stats, false, err
	}
	wrote, err = store.WriteIndex(ctx, h.opts.IndexRows)
	return stats, wrote, err
}
