package loss_test

import (
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
)

func TestKindValidation(t *testing.T) {
	valid := []loss.Kind{
		loss.Dropped, loss.Degraded, loss.Extra,
		loss.NotWritten, loss.CommentLost, loss.Unsupported,
	}
	for _, k := range valid {
		if !k.IsValid() {
			t.Errorf("Kind(%q).IsValid() = false, want true", k)
		}
	}
	if loss.Kind("").IsValid() || loss.Kind("ignored").IsValid() {
		t.Fatal("empty or unknown Kind should be invalid")
	}
}

func TestReportImmutabilityAndCounting(t *testing.T) {
	var empty loss.Report
	if !empty.Empty() || empty.Count(loss.Dropped) != 0 {
		t.Fatal("zero Report must be empty with zero counts")
	}

	l1 := loss.Loss{Vendor: "codex", Path: "hooks[0]", Kind: loss.Dropped, Detail: "unsupported"}
	l2 := loss.Loss{Vendor: "gemini", Path: "tools", Kind: loss.Degraded, Detail: "flattened"}
	l3 := loss.Loss{Vendor: "codex", Path: "mcp", Kind: loss.Dropped}

	base := empty.With(l1)
	branchA := base.With(l2)
	branchB := base.With(l3)

	if !empty.Empty() || len(base.Items) != 1 {
		t.Fatal("With mutated receiver report")
	}
	if branchA.Count(loss.Dropped) != 1 || branchA.Count(loss.Degraded) != 1 {
		t.Fatalf("branchA counts wrong: %+v", branchA)
	}
	if branchB.Count(loss.Dropped) != 2 || branchB.Count(loss.Degraded) != 0 {
		t.Fatalf("branchB aliased branchA or miscounted: %+v", branchB)
	}

	raw, err := json.Marshal(branchA)
	if err != nil {
		t.Fatalf("Marshal Report failed: %v", err)
	}
	var decoded loss.Report
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded.Items) != 2 || decoded.Items[0] != l1 {
		t.Fatalf("Report JSON round-trip = (%+v, %v)", decoded, err)
	}
}
