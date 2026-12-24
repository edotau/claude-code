package memo_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

var (
	benchTerms = []string{"optimize", "dispatch", "subagent", "routing", "provider", "benchmark", "test"}
	benchPaths = []string{"./internal/dispatch/exec/supervisor.go", "./internal/gateway/agentmodels.go", "internal/core/memo/category.go"}
	benchHits  = []memo.RecallHit{
		{
			DocID:       "feedback/testing.md",
			Name:        "feedback-fix-tests-not-the-gate",
			Description: "Test hygiene rulings: fix slow tests not the gate or compute, 10-15 s package budget",
			Category:    memo.CategoryTestingVerification,
			Snippet:     "Run per-test coverage and bench timing before changing gates.",
			Terms:       2,
			Coverage:    0.6,
			Cosine:      0.4,
		},
		{
			DocID:       "feedback/dispatch.md",
			Name:        "dispatch-pool-routing",
			Description: "Pool routing rules for subagent leaf dispatches across providers",
			Category:    memo.CategoryAgentsDispatch,
			Snippet:     "Always pass --pool databricks for fan-out leaves.",
			Terms:       2,
		},
		{
			DocID:       "project/unrelated.md",
			Name:        "unrelated-ui-theme",
			Description: "Color palette notes for terminal tables",
			Category:    memo.CategoryCodeDesign,
			Snippet:     "Muted border colors in dark mode.",
		},
	}
	benchFrontmatter = memo.Frontmatter{
		Name:        "provider-quota-backoff",
		Description: "Databricks provider profile fallback and cooldown retry handling",
		Keywords:    []string{"databricks", "profile", "quota", "routing"},
		Repo:        "claude-code",
	}
	benchBody = "When a Databricks serving profile returns 429 quota exceeded, rotate to the next healthy profile in the pool."
)

func BenchmarkFeedbackCategoryInfer(b *testing.B) {
	var zero memo.FeedbackCategory
	b.ReportAllocs()
	for b.Loop() {
		cats := zero.Infer(benchTerms, benchPaths, "claude-code")
		if len(cats) == 0 {
			b.Fatal("expected categories")
		}
	}
}

func BenchmarkClassifyFeedback(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if cat := benchFrontmatter.ClassifyFeedback(benchBody); cat == "" {
			b.Fatal("empty category")
		}
	}
}

func BenchmarkRecallHitRelevant(b *testing.B) {
	words := []string{"test", "coverage", "dispatch"}
	b.ReportAllocs()
	for b.Loop() {
		kept := 0
		for _, h := range benchHits {
			if h.Relevant(words) {
				kept++
			}
		}
		if kept != 2 {
			b.Fatalf("kept = %d, want 2", kept)
		}
	}
}
