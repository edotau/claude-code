package coord_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/coord"
)

func TestFailureRecordClaimResolve(t *testing.T) {
	root := t.TempDir()
	store := coord.NewStore(root)
	failure, err := store.RecordFailure(subagents.Failure{
		Kind: subagents.FailureLaneGate, Subject: "lane-one", Summary: "gate failed", Log: "initial diagnostic",
	})
	if err != nil || failure.ID == "" || failure.Seq != 1 || failure.State != status.WorkPending {
		t.Fatalf("RecordFailure = %+v, %v", failure, err)
	}
	unclaimed, err := store.Unclaimed()
	if err != nil || len(unclaimed) != 1 || unclaimed[0].ID != failure.ID {
		t.Fatalf("Unclaimed = %+v, %v", unclaimed, err)
	}
	if err := store.ClaimFailure(failure.ID, "repairer"); err != nil {
		t.Fatal(err)
	}
	if unclaimed, err := store.Unclaimed(); err != nil || len(unclaimed) != 0 {
		t.Fatalf("claimed failure still unclaimed: %+v, %v", unclaimed, err)
	}
	open, err := store.ListFailures(true)
	if err != nil || len(open) != 1 || open[0].State != status.WorkRunning || open[0].Job != "repairer" {
		t.Fatalf("claimed failure = %+v, %v", open, err)
	}
	if err := store.ResolveFailure(failure.ID, "repaired"); err != nil {
		t.Fatal(err)
	}
	reopened := coord.NewStore(root)
	if open, err := reopened.ListFailures(true); err != nil || len(open) != 0 {
		t.Fatalf("resolved failure still open: %+v, %v", open, err)
	}
	all, err := reopened.ListFailures(false)
	if err != nil || len(all) != 1 || all[0].State != status.WorkPassed ||
		all[0].Log != "initial diagnostic\nrepaired" || all[0].Job != "repairer" || all[0].Seq != failure.Seq {
		t.Fatalf("resolved record = %+v, %v", all, err)
	}
	next, err := reopened.RecordFailure(subagents.Failure{Summary: "another failure"})
	if err != nil || next.Seq != 2 || next.ID == failure.ID {
		t.Fatalf("next failure = %+v, %v", next, err)
	}
	if err := reopened.ClaimFailure("missing", "repairer"); err == nil {
		t.Fatal("claim accepted unknown failure")
	}
	if err := reopened.ResolveFailure("missing", "repaired"); err == nil {
		t.Fatal("resolve accepted unknown failure")
	}
}
