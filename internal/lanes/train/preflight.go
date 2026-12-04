package train

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/paths"
)

type stackedLane struct {
	item      QueueItem
	beforeOID string
	afterOID  string
}

type stageAResult struct {
	alreadyLanded []Outcome
	ejected       []Outcome
	candidates    []stackedLane
}

func (t *Train) runStageA(ctx context.Context, headOID string, items []QueueItem) (stageAResult, error) {
	var res stageAResult
	start := time.Now()
	defer func() { t.clock.add(&t.clock.rebase, time.Since(start)) }()
	items, available, err := t.queueWithParents(ctx, headOID, t.dedupQueueItems(ctx, items))
	if err != nil {
		return res, err
	}
	cur := headOID
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		ok, err := t.parentsAvailable(ctx, it, available)
		if err != nil || !ok {
			if err != nil {
				return res, err
			}
			continue
		}
		it.BaseOID = t.resolveItemBaseOID(ctx, headOID, it)
		if t.isAlreadyLanded(ctx, headOID, it) {
			out, tip, err := t.recordAlreadyLanded(ctx, headOID, it)
			if err != nil {
				return res, err
			}
			res.alreadyLanded = append(res.alreadyLanded, out)
			markParentStacked(available, it.Lane, headOID, tip)
			continue
		}
		next, ej, err := t.stageOneItem(ctx, cur, it)
		if err != nil {
			return res, err
		}
		if ej != nil {
			res.ejected = append(res.ejected, *ej)
			continue
		}
		res.candidates = append(res.candidates, stackedLane{item: it, beforeOID: cur, afterOID: next})
		markParentStacked(available, it.Lane, next, it.TipOID)
		cur = next
	}
	return res, nil
}

func (t *Train) stageOneItem(ctx context.Context, cur string, it QueueItem) (string, *Outcome, error) {
	if blocked, reason := t.checkNewTests(ctx, it); blocked {
		out, err := t.ejectQueued(ctx, it, Outcome{Lane: it.Lane, BeforeOID: cur, Reason: reason})
		return "", &out, err
	}
	if blocked, reason := t.checkReviewBlocked(ctx, it); blocked {
		out, err := t.ejectQueued(ctx, it, Outcome{Lane: it.Lane, BeforeOID: cur, Reason: reason, ReviewBlocked: true})
		return "", &out, err
	}
	nextOID, out := t.stackOneCandidate(ctx, cur, it)
	if out != nil {
		ej, err := t.ejectQueued(ctx, it, *out)
		return "", &ej, err
	}
	return nextOID, nil, nil
}

// dedupQueueItems keeps only the newest queue item per lane and deletes all earlier stale refs.
func (t *Train) dedupQueueItems(ctx context.Context, items []QueueItem) []QueueItem {
	latestIdx := make(map[string]int, len(items))
	for i, it := range items {
		if prev, ok := latestIdx[it.Lane]; !ok || it.QueuedAt >= items[prev].QueuedAt {
			latestIdx[it.Lane] = i
		}
	}
	kept := make([]QueueItem, 0, len(latestIdx))
	var stale []QueueItem
	for i, it := range items {
		if latestIdx[it.Lane] == i {
			kept = append(kept, it)
		} else {
			stale = append(stale, it)
		}
	}
	if len(stale) > 0 {
		_ = t.deleteQueueRefs(ctx, stale...)
	}
	return kept
}

func (t *Train) resolveItemBaseOID(ctx context.Context, headOID string, it QueueItem) string {
	recorded := strings.TrimSpace(it.BaseOID)
	if recorded == "" {
		recorded = t.readWorktreeBaseRef(ctx, it.Lane)
	}
	return ReplayBase(ctx, t.git, recorded, headOID, it.TipOID)
}

// ReplayBase picks the replay base; a recorded base older than merge-base(head, tip) is a rebased lane's stale fork.
func ReplayBase(ctx context.Context, g *gitx.Runner, recorded, head, tip string) string {
	mb, err := g.MergeBase(ctx, head, tip)
	if err != nil || mb == "" {
		return cmp.Or(recorded, head)
	}
	if recorded == "" || recorded == mb {
		return mb
	}
	if stale, err := g.IsAncestor(ctx, recorded, mb); err == nil && stale {
		return mb
	}
	// a child rebased off its parent's original tip no longer descends from the recorded base: replay its own commits
	if on, err := g.IsAncestor(ctx, recorded, tip); err == nil && !on {
		return mb
	}
	return recorded
}

func (t *Train) readWorktreeBaseRef(ctx context.Context, laneName string) string {
	rawPath := filepath.Join(t.cfg.CommonGitDir, "worktrees", laneName, filepath.FromSlash(refs.WorktreeBaseRef))
	if data, err := os.ReadFile(rawPath); err == nil {
		if oid := strings.TrimSpace(string(data)); oid != "" {
			return oid
		}
	}
	laneDir := filepath.Join(t.cfg.LanesRoot, laneName)
	if paths.FileExists(filepath.Join(laneDir, ".git")) {
		if oid, err := gitx.New(laneDir).RevParse(ctx, refs.WorktreeBaseRef); err == nil && oid != "" {
			return oid
		}
	}
	return ""
}

func (t *Train) isAlreadyLanded(ctx context.Context, headOID string, it QueueItem) bool {
	if it.TipOID == headOID || it.TipOID == it.BaseOID {
		return true
	}
	anc, err := t.git.IsAncestor(ctx, it.TipOID, headOID)
	return err == nil && anc
}

func (t *Train) checkReviewBlocked(ctx context.Context, it QueueItem) (bool, string) {
	start := time.Now()
	defer func() { t.clock.add(&t.clock.ledger, time.Since(start)) }()
	if t.cfg.NoVerify || t.cfg.SkipReviewCheck || t.reviews == nil {
		return false, ""
	}
	verdict, found, err := t.reviews.RecordedForRange(ctx, it.BaseOID, it.TipOID)
	if err != nil {
		return true, "review check error: " + err.Error()
	}
	if !found {
		return true, "missing review verdict for patch range"
	}
	if !verdict.Clean {
		return true, "review verdict is not clean"
	}
	return false, ""
}

func (t *Train) stackOneCandidate(ctx context.Context, curOID string, it QueueItem) (string, *Outcome) {
	newTip, conflict, err := replayInMemory(ctx, t.git, curOID, it.BaseOID, it.TipOID)
	if err != nil {
		return "", &Outcome{
			Lane:      it.Lane,
			BeforeOID: curOID,
			Reason:    "replay failed: " + err.Error(),
			Err:       err,
		}
	}
	if conflict {
		resDir := t.provisionResolverWorktree(ctx, it.Lane, curOID, it.TipOID)
		return "", &Outcome{
			Lane:        it.Lane,
			BeforeOID:   curOID,
			Reason:      "merge conflict",
			ResolverDir: resDir,
			Conflict:    true,
		}
	}
	return newTip, nil
}

func replayInMemory(ctx context.Context, g *gitx.Runner, onto, base, tip string) (string, bool, error) {
	newTip, conflict, err := g.Replay(ctx, onto, base, tip)
	if err == nil {
		return newTip, conflict, nil
	}
	return g.ReplayFallback(ctx, onto, base, tip)
}

func (t *Train) provisionResolverWorktree(ctx context.Context, laneName, curOID, tipOID string) string {
	if strings.TrimSpace(t.cfg.LanesRoot) == "" || !paths.SafeName(laneName) {
		return ""
	}
	// Key by lane, onto commit, and lane tip so a new tip or moved target gets a clean dir.
	slug := laneName + "-" + curOID[:min(12, len(curOID))] + "-" + tipOID[:min(12, len(tipOID))]
	resDir := filepath.Join(t.cfg.LanesRoot, ".resolve", slug)
	if paths.FileExists(filepath.Join(resDir, ".git")) {
		return resDir
	}
	if err := os.MkdirAll(filepath.Dir(resDir), 0o755); err != nil {
		return ""
	}
	_, _ = t.git.Write(ctx, "worktree", "prune")
	if _, err := t.git.Write(ctx, "worktree", "add", "--detach", resDir, curOID); err != nil {
		return ""
	}
	return resDir
}
