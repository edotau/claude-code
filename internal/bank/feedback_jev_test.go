package bank

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/jev"
)

func newFeedbackJevStub(t *testing.T, calls *atomic.Int32, seenCat *atomic.Bool) *jev.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req jev.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode jev request: %v", err)
		}
		_, hasCat := req.Questions["category"]
		seenCat.Store(hasCat)
		answers := map[string]jev.Answer{"same_topic_0": {Type: "noul", Noul: 0.91}}
		if hasCat {
			answers["category"] = jev.Answer{
				Type:   "choice",
				Choice: string(memo.CategoryReviewRelease),
				Probabilities: map[string]float64{
					string(memo.CategoryReviewRelease): 0.88,
					string(memo.CategoryOwnerWorkflow): 0.12,
				},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jev.Response{Model: "jev-test", Answers: answers})
	}))
	t.Cleanup(srv.Close)
	client, err := jev.NewClient(srv.URL+"/v1/systemone", 500*time.Millisecond)
	if err != nil {
		t.Fatalf("jev.NewClient: %v", err)
	}
	return client
}

func TestResolveFeedbackTargetWithJevRefinesInferredAndDedup(t *testing.T) {
	ctx := t.Context()
	store := openFeedbackBank(t)
	seed := memo.Note{
		Path: "feedback/feedback-review-caps.md",
		Frontmatter: memo.Frontmatter{
			Name: "feedback-review-caps", Description: "Cap review loops at three rounds",
			Type: memo.NoteFeedback, Category: memo.CategoryReviewRelease,
		},
		Body: "Defer non-bug findings after round three.",
	}
	if _, err := store.RememberFeedback(ctx, seed, "", true, false); err != nil {
		t.Fatalf("seed: %v", err)
	}
	var calls atomic.Int32
	var seenCategoryQ atomic.Bool
	store.SetJev(newFeedbackJevStub(t, &calls, &seenCategoryQ))

	inferred := memo.Note{
		Path:        "feedback/new-cap.md",
		Frontmatter: memo.Frontmatter{Name: "new-cap", Description: "Three round review limit", Type: memo.NoteFeedback},
		Body:        "Limit review rounds to three.",
	}
	res, err := store.ResolveFeedbackTarget(ctx, inferred, "")
	if err != nil || !seenCategoryQ.Load() || calls.Load() != 1 || res.Category != memo.CategoryReviewRelease || res.TargetPath != seed.Path {
		t.Fatalf("refined = (%+v, err=%v, calls=%d, catQ=%v), want review-release & %s", res, err, calls.Load(), seenCategoryQ.Load(), seed.Path)
	}

	explicit := inferred
	explicit.Frontmatter.Category = memo.CategoryCodeDesign
	resExp, err := store.ResolveFeedbackTarget(ctx, explicit, "")
	if err != nil || seenCategoryQ.Load() || resExp.Category != memo.CategoryCodeDesign {
		t.Fatalf("explicit category mutated or queried: res=%+v err=%v catQ=%v", resExp, err, seenCategoryQ.Load())
	}
}

func TestResolveFeedbackTargetFailsOpenOnJevError(t *testing.T) {
	ctx := t.Context()
	store := openFeedbackBank(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	}))
	defer srv.Close()

	client, err := jev.NewClient(srv.URL+"/v1/systemone", 300*time.Millisecond)
	if err != nil {
		t.Fatalf("jev.NewClient: %v", err)
	}
	store.SetJev(client)

	cand := memo.Note{
		Path:        "feedback/test-gate.md",
		Frontmatter: memo.Frontmatter{Name: "test-gate", Description: "Run go test -race", Type: memo.NoteFeedback},
		Body:        "Keep tests fast and verify race safety.",
	}
	res, err := store.ResolveFeedbackTarget(ctx, cand, "")
	if err != nil || res.Category != memo.CategoryTestingVerification {
		t.Fatalf("fail-open ResolveFeedbackTarget = (%+v, %v), want testing-verification with nil error", res, err)
	}
}
