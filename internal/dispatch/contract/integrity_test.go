package contract

import (
	"errors"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestStoreLifecycleAndReassign(t *testing.T) {
	if _, err := NewStore(""); err == nil {
		t.Fatal("NewStore(\"\") succeeded, want error")
	}
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	id := ids.ContractID("20261204T120000.000-claude")
	opened, err := store.Open(Contract{
		ID: id, Scope: Scope{Unit: "pkg", Kind: KindFile}, Owner: Party{Role: RoleOwner},
		Terms: []Term{TermGate, TermHandback},
	})
	if err != nil || opened.State != status.ContractOpened || len(opened.Holders) != 1 {
		t.Fatalf("Open = (%+v, %v), want opened contract with 1 holder", opened, err)
	}
	if _, err := store.Open(Contract{ID: id, Scope: Scope{Kind: KindFile}, Owner: Party{Role: RoleOwner}}); err == nil {
		t.Fatal("duplicate Open succeeded, want error")
	}
	if _, err := store.Open(Contract{
		ID: "20261204T120001.000-claude", Scope: Scope{Kind: "bogus"}, Owner: Party{Role: RoleOwner},
	}); err == nil {
		t.Fatal("Open with unknown kind succeeded, want error")
	}
	var transErr *TransitionError
	hb := subagents.Handback{Status: status.HandbackDone, Summary: "done", Unfixed: []string{}}
	if _, err := store.Verify(id, hb, nil); !errors.As(err, &transErr) {
		t.Fatalf("Verify before Start err = %v, want *TransitionError", err)
	}
	if _, err := store.Start(id); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := store.Reassign(id, "20261204T120002.000-codex"); err != nil {
		t.Fatalf("Reassign: %v", err)
	}
	if _, err := store.Reassign(id, "20261204T120003.000-gemini"); !errors.As(err, &transErr) {
		t.Fatalf("second Reassign err = %v, want *TransitionError", err)
	}
	checks := []subagents.Check{{Name: "vet", Verdict: status.VerdictPass, By: subagents.ActorOwner}}
	if _, err := store.Verify(id, hb, checks); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	closed, err := store.Close(id, hb)
	if err != nil || closed.State != status.ContractClosed || len(closed.Holders) != 2 {
		t.Fatalf("Close = (%+v, %v), want closed with 2 holders", closed, err)
	}
	if _, err := store.Fail(id, FailCanceled); !errors.As(err, &transErr) {
		t.Fatalf("Fail on closed contract err = %v, want *TransitionError", err)
	}
}

func TestFleetJoinAndLimit(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ownerID := ids.ContractID("20261204T120100.000-claude")
	child1 := ids.ContractID("20261204T120101.000-codex")
	child2 := ids.ContractID("20261204T120102.000-gemini")
	if _, err := store.Open(Contract{
		ID: ownerID, Scope: Scope{Kind: KindTask}, Owner: Party{Role: RoleOwner},
		Limits: meter.BudgetSpec{MaxLeaves: 1},
	}); err != nil {
		t.Fatalf("Open owner: %v", err)
	}
	if _, err := store.Start(ownerID); err != nil {
		t.Fatalf("Start owner: %v", err)
	}
	if _, err := store.Open(Contract{ID: child1, Scope: Scope{Kind: KindFile}, Owner: Party{Role: RoleFleet}}); err == nil {
		t.Fatal("Open fleet child without parent succeeded, want error")
	}
	for _, cid := range []ids.ContractID{child1, child2} {
		if _, err := store.Open(Contract{
			ID: cid, Parent: ownerID, Scope: Scope{Kind: KindFile}, Owner: Party{Role: RoleFleet},
		}); err != nil {
			t.Fatalf("Open child %s: %v", cid, err)
		}
	}
	if _, err := store.Start(child1); err != nil {
		t.Fatalf("Start child1: %v", err)
	}
	res, err := store.Join(ownerID, child1)
	if err != nil || !res.Joined || res.Counts.Running != 1 {
		t.Fatalf("Join child1 = (%+v, %v), want joined with 1 running", res, err)
	}
	if dup, err := store.Join(ownerID, child1); err != nil || !dup.Joined {
		t.Fatalf("idempotent Join = (%+v, %v), want joined", dup, err)
	}
	blocked, err := store.Join(ownerID, child2)
	if err != nil || blocked.Joined || blocked.Limit == nil || blocked.Limit.Budget != meter.BudgetLeaves {
		t.Fatalf("Join child2 = (%+v, %v), want leaves limit hit", blocked, err)
	}
	if _, err := store.Fail(child1, FailLimit); err != nil {
		t.Fatalf("Fail child1: %v", err)
	}
	counts, err := store.Counts(ownerID)
	if err != nil || counts.Joined != 1 || counts.Running != 0 || counts.Finished != 1 {
		t.Fatalf("Counts = (%+v, %v), want joined=1 running=0 finished=1", counts, err)
	}
}
