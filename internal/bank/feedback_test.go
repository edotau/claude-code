package bank

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

func openFeedbackBank(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	store, err := Open(t.Context(), filepath.Join(dir, "memory"), filepath.Join(dir, "state", "memory.db"))
	if err != nil {
		t.Fatalf("bank.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestRememberFeedbackAppendAuditAndCategoryRecallBoost(t *testing.T) {
	ctx := t.Context()
	store := openFeedbackBank(t)
	first := memo.Note{
		Path: "feedback/feedback-worktree-lanes.md",
		Frontmatter: memo.Frontmatter{
			Name: "feedback-worktree-lanes", Description: "Reuse one review-fixes worktree lane across review rounds",
			Type: memo.NoteFeedback, Category: memo.CategoryWorktreesGit,
		},
		Body: "Reuse one review-fixes worktree branch and land cleanly with worktree land.",
	}
	w1, err := store.RememberFeedback(ctx, first, "", false, false)
	if err != nil || w1.Action != "created" || w1.Resolution.Category != memo.CategoryWorktreesGit {
		t.Fatalf("first RememberFeedback = (%+v, %v), want created/worktrees-git", w1, err)
	}
	second := memo.Note{
		Path: "feedback/feedback-lane-reuse-extra.md",
		Frontmatter: memo.Frontmatter{
			Name: "feedback-lane-reuse-extra", Description: "Reuse one worktree lane branch when landing", Type: memo.NoteFeedback,
		},
		Body: "Stage named files in the worktree branch and land cleanly instead of creating extra lanes.",
	}
	if w2, err := store.RememberFeedback(ctx, second, "", false, false); err != nil || w2.Action != "appended" || w2.Path != first.Path {
		t.Fatalf("second RememberFeedback = (%+v, %v), want appended to %s", w2, err, first.Path)
	}
	forced := first
	forced.Path, forced.Frontmatter.Name = "feedback/feedback-worktree-lanes-dup.md", "feedback-worktree-lanes-dup"
	if w3, err := store.RememberFeedback(ctx, forced, "", true, false); err != nil || w3.Action != "created" {
		t.Fatalf("forceNew RememberFeedback = (%+v, %v), want created", w3, err)
	}
	if audit, err := store.AuditFeedback(ctx); err != nil || len(audit.Overlaps) == 0 {
		t.Fatalf("AuditFeedback = (%+v, %v), want overlap detected for forced duplicate", audit, err)
	}
}

func TestRecallBoostsCategoryMatchedFeedback(t *testing.T) {
	ctx := t.Context()
	store := openFeedbackBank(t)

	matched := memo.Note{
		Path: "feedback/feedback-race-testing.md",
		Frontmatter: memo.Frontmatter{
			Name:        "feedback-race-testing",
			Description: "Zebra verification gate rule",
			Type:        memo.NoteFeedback,
			Category:    memo.CategoryTestingVerification,
		},
		Body: "Run zebra verification checks cleanly before push.",
	}
	offCat := memo.Note{
		Path: "feedback/feedback-zebra-owner.md",
		Frontmatter: memo.Frontmatter{
			Name:        "feedback-zebra-owner",
			Description: "Zebra verification gate rule",
			Type:        memo.NoteFeedback,
			Category:    memo.CategoryOwnerWorkflow,
		},
		Body: "Run zebra verification checks cleanly before push.",
	}
	for _, n := range []memo.Note{offCat, matched} {
		if _, err := store.RememberFeedback(ctx, n, "", true, false); err != nil {
			t.Fatalf("seed %s: %v", n.Path, err)
		}
	}

	res, err := store.Recall(ctx, memo.RecallRequest{
		Query: "zebra test verification race",
		Limit: 2,
	})
	if err != nil || len(res.Hits) < 2 {
		t.Fatalf("Recall = (%+v, %v), want >= 2 hits", res.Hits, err)
	}
	if res.Hits[0].Path != matched.Path {
		t.Fatalf("top hit = %s (cat=%s), want category-matched %s ahead of %s",
			res.Hits[0].Path, res.Hits[0].Category, matched.Path, offCat.Path)
	}
}
