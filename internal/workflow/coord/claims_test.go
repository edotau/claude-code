package coord_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/workflow/coord"
)

func TestAdvisoryClaimConflictAndRelease(t *testing.T) {
	store := coord.NewStore(t.TempDir())
	first := subagents.Claim{Kind: subagents.ClaimFile, Subject: "internal/dispatch", Holder: "alpha"}
	if conflicts, err := store.Claim(first); err != nil || len(conflicts) != 0 {
		t.Fatalf("first Claim = %+v, %v", conflicts, err)
	}
	if conflicts, err := store.Claim(first); err != nil || len(conflicts) != 0 {
		t.Fatalf("same holder reclaim = %+v, %v", conflicts, err)
	}
	second := subagents.Claim{Kind: subagents.ClaimFile, Subject: "internal/dispatch/plan/parse.go", Holder: "beta"}
	conflicts, err := store.Claim(second)
	if err != nil || len(conflicts) != 1 || conflicts[0].Holder != "alpha" {
		t.Fatalf("overlapping Claim = %+v, %v", conflicts, err)
	}
	active, err := store.Active()
	if err != nil || len(active) != 2 {
		t.Fatalf("advisory conflict must retain both claims: %+v, %v", active, err)
	}
	overlaps, err := store.Overlaps([]string{"internal/dispatch/plan/parse.go"})
	if err != nil || len(overlaps) != 2 {
		t.Fatalf("Overlaps = %+v, %v", overlaps, err)
	}
	if err := store.Release("alpha"); err != nil {
		t.Fatal(err)
	}
	active, err = store.Active()
	if err != nil || len(active) != 1 || active[0].Holder != "beta" {
		t.Fatalf("release removed wrong holder: %+v, %v", active, err)
	}
	if err := store.Release("beta"); err != nil {
		t.Fatal(err)
	}
	if conflicts, err := store.Claim(first); err != nil || len(conflicts) != 0 {
		t.Fatalf("released claim still conflicts: %+v, %v", conflicts, err)
	}
	if err := store.Release("alpha"); err != nil {
		t.Fatal(err)
	}
	if active, err := store.Active(); err != nil || len(active) != 0 {
		t.Fatalf("released claims remain: %+v, %v", active, err)
	}
}
