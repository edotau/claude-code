package remember

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
)

// onWrite reindexes the bank after memory/ edits, or triggers a background codegraph sync after repo code edits.
func (h *handler) onWrite(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	if !in.IsWrite() {
		return allow(), nil
	}
	rel, ok := relUnder(h.opts.MemoryDir, toolPath(in))
	if !ok || !strings.HasSuffix(rel, ".md") || rel == bank.IndexFile {
		if root, _ := repoOf(in.CWD); root != "" {
			if _, inRepo := relUnder(root, toolPath(in)); inRepo {
				h.triggerGraphSync(ctx, root)
			}
		}
		return allow(), nil
	}
	root, repo := repoOf(in.CWD)
	var msgs []string
	if strings.HasPrefix(rel, handoffsDir+"/") { // before the reindex, which reads the header for a claim
		if msg := h.stampHandoff(filepath.Join(h.opts.MemoryDir, filepath.FromSlash(rel)), in.SessionID, repo); msg != "" {
			msgs = append(msgs, msg)
		}
	}
	if sameDir(root, h.opts.MemoryDir) {
		repo = "" // a session inside the bank's own checkout has no project; its name must not scope the note
	}
	res, err := h.reindex(ctx, rel, repo)
	if err != nil {
		return allow(), err
	}
	if res.stats.Changed+res.stats.Moved+res.stats.Removed > 0 || res.wrote {
		msg := fmt.Sprintf("memory: reindexed %s (%d changed, %d moved, %d removed)", rel, res.stats.Changed,
			res.stats.Moved, res.stats.Removed)
		if res.scoped {
			msg += "; scoped to repo " + repo + " (frontmatter `scope: global` keeps a note in every repo)"
		}
		if res.wrote {
			msg += "; MEMORY.md regenerated"
		}
		msgs = append(msgs, msg)
	}
	if notice := h.reportNotice(rel); notice != "" {
		msgs = append(msgs, notice)
	}
	if res.feedbackNotice != "" {
		msgs = append(msgs, res.feedbackNotice)
	}
	dec := notify(strings.Join(msgs, "; "))
	if res.feedbackNotice != "" {
		dec.AdditionalContext = res.feedbackNotice
	}
	return dec, nil
}

type reindexResult struct {
	stats          bank.ReindexStats
	scoped         bool
	wrote          bool
	feedbackNotice string
}

// reportNotice names the memo.Report sections a file under reports/ lacks; it never changes or rejects the file.
func (h *handler) reportNotice(rel string) string {
	if !strings.HasPrefix(rel, "reports/") {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(h.opts.MemoryDir, filepath.FromSlash(rel)))
	if err != nil {
		return ""
	}
	missing := memo.Report{}.MissingIn(string(raw))
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("memory: report %s has no %s section (shape: docs/templates/report.md); notice only",
		rel, strings.Join(missing, ", "))
}

// reindex opens the bank read-write, brings it in line with the files, gives a note this write created the session's
// repo (D2), rewrites MEMORY.md when it changed, and inspects feedback writes for missing category or overlap (R40).
func (h *handler) reindex(ctx context.Context, rel, repo string) (res reindexResult, err error) {
	store, err := bank.Open(ctx, h.opts.MemoryDir, h.opts.DBPath)
	if err != nil {
		return res, err
	}
	defer closeStore(store, &err)
	known, err := store.KnownNote(ctx, rel)
	if err != nil {
		return res, err
	}
	if res.stats, err = store.Reindex(ctx); err != nil || res.stats.Busy {
		return res, err
	}
	if !known { // a moved or copied note keeps the scopes it had under its old path
		if res.scoped, err = store.ScopeCreated(ctx, rel, repo); err != nil {
			return res, err
		}
	}
	if res.wrote, err = store.WriteIndex(ctx, h.opts.IndexRows); err != nil {
		return res, err
	}
	if strings.HasPrefix(rel, "feedback/") && (res.stats.Changed > 0 || !known) {
		res.feedbackNotice, err = store.InspectFeedbackWrite(ctx, rel, !known)
	}
	return res, err
}
