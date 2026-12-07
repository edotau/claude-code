package remember

import (
	"context"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
)

// onWrite reindexes the bank and regenerates MEMORY.md after a tool edits a note under memory/; notes are never split.
func (h *handler) onWrite(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	if !in.IsWrite() {
		return allow(), nil
	}
	rel, ok := relUnder(h.opts.MemoryDir, toolPath(in))
	if !ok || !strings.HasSuffix(rel, ".md") || rel == bank.IndexFile {
		return allow(), nil
	}
	_, repo := repoOf(in.CWD)
	stats, scoped, wrote, err := h.reindex(ctx, rel, repo)
	if err != nil {
		return allow(), err
	}
	if stats.Changed+stats.Moved+stats.Removed == 0 && !wrote {
		return allow(), nil
	}
	msg := fmt.Sprintf("memory: reindexed %s (%d changed, %d moved, %d removed)", rel, stats.Changed, stats.Moved,
		stats.Removed)
	if scoped {
		msg += "; scoped to repo " + repo + " (frontmatter `scope: global` keeps a note in every repo)"
	}
	if wrote {
		msg += "; MEMORY.md regenerated"
	}
	return notify(msg), nil
}

// reindex opens the bank read-write, brings it in line with the files, gives a note this write created the session's
// repo (D2), and rewrites MEMORY.md when it changed.
func (h *handler) reindex(ctx context.Context, rel, repo string) (stats bank.ReindexStats, scoped, wrote bool,
	err error) {
	store, err := bank.Open(ctx, h.opts.MemoryDir, h.opts.DBPath)
	if err != nil {
		return stats, false, false, err
	}
	defer closeStore(store, &err)
	existed, err := store.HasDoc(ctx, rel)
	if err != nil {
		return stats, false, false, err
	}
	if stats, err = store.Reindex(ctx); err != nil || stats.Busy {
		return stats, false, false, err
	}
	if !existed && stats.Moved == 0 { // a moved note keeps the scopes it had under its old path
		if scoped, err = store.ScopeCreated(ctx, rel, repo); err != nil {
			return stats, false, false, err
		}
	}
	wrote, err = store.WriteIndex(ctx, h.opts.IndexRows)
	return stats, scoped, wrote, err
}
