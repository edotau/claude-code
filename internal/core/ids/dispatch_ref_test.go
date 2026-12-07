package ids_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
)

func TestDispatchAndFindingIDs(t *testing.T) {
	d := ids.DispatchID("20261204T120000.000-claude")
	if !d.IsValid() || d.Stamp() != "20261204T120000.000" || d.Agent() != "claude" {
		t.Fatalf("DispatchID = (%q, %q, valid=%v)", d.Stamp(), d.Agent(), d.IsValid())
	}
	if bad := ids.DispatchID("bad-id"); bad.IsValid() || bad.Stamp() != "" || bad.Agent() != "" {
		t.Fatalf("invalid DispatchID leaked parts: %q", bad)
	}
	hop := d.Hop(1)
	if !hop.IsValid() || hop.Dispatch() != d || hop.N() != 1 || d.Hop(0).IsValid() {
		t.Fatalf("HopRef = %q (valid=%v)", hop, hop.IsValid())
	}
	if c := d.Contract(); !c.IsValid() || c.Dispatch() != d {
		t.Fatalf("ContractID = %q", c)
	}

	stage := ids.RunID("run-20261204T120000.000-0123ab").Order("R1").Stage("review")
	finding := ids.FindingID(string(stage) + "#codex-1-3")
	if !finding.IsValid() || finding.Stage() != stage || finding.Key().Step() != "codex" ||
		finding.Key().Round() != 1 || finding.Key().N() != 3 {
		t.Fatalf("FindingID parse failed: %q", finding)
	}
	if ids.FindingKey("codex-01-1").IsValid() {
		t.Fatal("leading-zero counter in FindingKey must be invalid")
	}
}
