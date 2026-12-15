package memo_test

import (
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

func TestFeedbackCategoryValidationParseAndInfer(t *testing.T) {
	all := memo.FeedbackCategory("").All()
	if len(all) != 10 {
		t.Fatalf("len(All()) = %d, want 10", len(all))
	}
	for _, cat := range all {
		if !cat.IsValid() {
			t.Fatalf("canonical category %q reported invalid", cat)
		}
		if got, ok := memo.FeedbackCategory("").Parse("group:" + string(cat)); !ok || got != cat {
			t.Fatalf("Parse(group:%s) = (%q, %v), want %q", cat, got, ok, cat)
		}
	}
	if got, ok := memo.FeedbackCategory("").Parse("review-test"); !ok || got != memo.CategoryTestingVerification {
		t.Fatalf("Parse(review-test) = (%q, %v), want %q", got, ok, memo.CategoryTestingVerification)
	}
	if _, ok := memo.FeedbackCategory("").Parse("unknown-domain"); ok {
		t.Fatal("Parse(unknown-domain) = true, want false")
	}

	inferred := memo.FeedbackCategory("").Infer([]string{"worktree", "lane"}, []string{"skills/subagent-workflows/references/worktrees"}, "claude-code")
	if !slices.Contains(inferred, memo.CategoryWorktreesGit) {
		t.Fatalf("Infer(worktree/lane) = %v, want %q", inferred, memo.CategoryWorktreesGit)
	}
	proj := memo.FeedbackCategory("").Infer([]string{"cypress"}, nil, "digitalbtd-portal")
	if !slices.Contains(proj, memo.CategoryProjectSpecific) {
		t.Fatalf("Infer(external repo) = %v, want %q", proj, memo.CategoryProjectSpecific)
	}
}

func TestClassifyFeedbackRoutesRepresentativeDomains(t *testing.T) {
	cases := []struct {
		name string
		fm   memo.Frontmatter
		body string
		want memo.FeedbackCategory
	}{
		{
			name: "testing verification",
			fm:   memo.Frontmatter{Name: "feedback-race-gate", Description: "Run go test -race before push"},
			body: "Keep unit tests fast and verify coverage catches real breakage.",
			want: memo.CategoryTestingVerification,
		},
		{
			name: "worktrees git",
			fm:   memo.Frontmatter{Name: "feedback-lane-reuse", Description: "Reuse one worktree branch"},
			body: "Stage named files in the lane worktree and land onto main.",
			want: memo.CategoryWorktreesGit,
		},
		{
			name: "routing providers",
			fm:   memo.Frontmatter{Name: "feedback-databricks-pool", Description: "Spread models across provider accounts"},
			body: "Keep model routing in one overlay and rotate Databricks profiles.",
			want: memo.CategoryRoutingProviders,
		},
		{
			name: "code design",
			fm:   memo.Frontmatter{Name: "feedback-layers", Description: "Strict downward package architecture"},
			body: "Keep CLI flags thin and extend existing typed schema packages.",
			want: memo.CategoryCodeDesign,
		},
		{
			name: "explicit valid category preserved",
			fm:   memo.Frontmatter{Name: "misc", Category: memo.CategoryReviewRelease},
			body: "Unrelated prose without trigger words.",
			want: memo.CategoryReviewRelease,
		},
	}
	for _, tc := range cases {
		if got := tc.fm.ClassifyFeedback(tc.body); got != tc.want {
			t.Errorf("%s: ClassifyFeedback = %q, want %q", tc.name, got, tc.want)
		}
	}
}
