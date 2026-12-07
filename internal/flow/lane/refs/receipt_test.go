package refs_test

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/store/statefile"
)

func TestRefNamingAndRegistry(t *testing.T) {
	if got := refs.LandedRef("alpha"); got != "refs/lanes/alpha/landed" {
		t.Fatalf("LandedRef = %q", got)
	}
	if got := refs.ReviewRef("abcdef0"); got != "refs/lanes-review/abcdef0" {
		t.Fatalf("ReviewRef = %q", got)
	}
	qref := refs.QueueRefFor("main", "alpha", time.Unix(1, 0))
	if !qref.IsValid() || qref.Target() != "main" || qref.Lane() != "alpha" {
		t.Fatalf("QueueRefFor = %q", qref)
	}
	reg, writers := statefile.NewRegistry(), statefile.NewWriterManifest()
	if err := refs.Register(reg, writers); err != nil {
		t.Fatal(err)
	}
	if !writers.Allowed(refs.WriterPackage, "lanes/demo/landed-202612.jsonl") {
		t.Fatal("writer manifest did not allow ledger pattern")
	}
	if _, err := refs.WriteQueue(t.Context(), t.TempDir(), "bad/seq", map[string]int{"x": 1}, ""); err == nil {
		t.Fatal("WriteQueue accepted slash in sequence")
	}
	if _, err := refs.WriteReview(t.Context(), t.TempDir(), "not-hex", []byte("{}"), ""); err == nil {
		t.Fatal("WriteReview accepted non-hex patch-id")
	}
}
