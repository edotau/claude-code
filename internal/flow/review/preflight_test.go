package review

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestFilterFindingsForLevelAndSplitBlocking(t *testing.T) {
	findings := []subagents.Finding{
		{ID: "f-crit", Severity: status.SeverityCritical, File: "a.go", Line: 10, Claim: "nil deref"},
		{ID: "f-high", Severity: status.SeverityHigh, File: "b.go", Line: 20, Claim: "race"},
		{ID: "f-med-1", Severity: status.SeverityMedium, File: "c.go", Line: 30, Claim: "long func"},
		{ID: "f-med-2", Severity: status.SeverityMedium, File: "d.go", Line: 40, Claim: "nested branch"},
		{ID: "f-low", Severity: status.SeverityLow, File: "e.go", Line: 50, Claim: "nit"},
		{ID: "f-fixed", Severity: status.SeverityCritical, File: "f.go", Line: 60, Claim: "fixed", Resolution: status.ResolutionFix},
	}

	highOnly := FilterFindingsForLevel(findings, status.SeverityHigh, 10)
	if len(highOnly) != 2 || highOnly[0].ID != "f-crit" || highOnly[1].ID != "f-high" {
		t.Fatalf("HIGH+ filter = %+v, want [f-crit, f-high]", highOnly)
	}

	capped := FilterFindingsForLevel(findings, status.SeverityLow, 3)
	if len(capped) != 3 || capped[0].Severity != status.SeverityCritical || capped[1].Severity != status.SeverityHigh || capped[2].Severity != status.SeverityMedium {
		t.Fatalf("capped LOW filter = %+v, want top 3 by severity", capped)
	}

	blocking, async := SplitBlockingFindings(findings, status.SeverityMedium)
	if len(blocking) != 2 || len(async) != 2 {
		t.Fatalf("SplitBlockingFindings(MEDIUM) = (%d blocking, %d async), want (2, 2)", len(blocking), len(async))
	}
	if blocking[0].ID != "f-crit" || blocking[1].ID != "f-high" {
		t.Fatalf("blocking = %+v, want critical and high only", blocking)
	}
	for _, f := range async {
		if IsBlockingFinding(f) {
			t.Fatalf("async slice contains blocking finding %+v", f)
		}
	}
}
