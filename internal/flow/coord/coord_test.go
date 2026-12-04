package coord_test

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/coord"
)

func TestMessagesMonotonicAcrossConcurrentSenders(t *testing.T) {
	root := t.TempDir()
	store := coord.NewStore(root)
	for i := 1; i <= 2; i++ {
		msg, err := store.SendMessage(subagents.Message{From: "author", To: "@reader", Text: fmt.Sprint(i)})
		if err != nil || msg.Seq != int64(i) || msg.ID.Seq() != i {
			t.Fatalf("SendMessage = %+v, %v; want sequence %d", msg, err, i)
		}
	}
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			msg, err := store.SendMessage(subagents.Message{From: "worker", To: "@reader", Text: fmt.Sprint(i + 3)})
			if err != nil || msg.Seq < 3 || int64(msg.ID.Seq()) != msg.Seq {
				t.Errorf("concurrent SendMessage = %+v, %v", msg, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	// Reopen to prove sequence and cursor state live on disk, not just in this Store instance.
	reopened := coord.NewStore(root)
	messages, err := reopened.History("", 0)
	if err != nil || len(messages) != workers+2 {
		t.Fatalf("History = %d messages, %v", len(messages), err)
	}
	seen := map[string]bool{}
	for i, msg := range messages {
		if msg.Seq != int64(i+1) || msg.ID.Seq() != i+1 || seen[msg.Text] {
			t.Fatalf("lost, duplicate or out-of-order message at %d: %+v", i, msg)
		}
		seen[msg.Text] = true
	}
	unread, err := reopened.ReadUnread("@reader")
	if err != nil || !reflect.DeepEqual(unread, messages) {
		t.Fatalf("ReadUnread = %+v, %v; want full ordered history", unread, err)
	}
	assertCursorAdvanced(t, root, int64(workers+3))
}

func assertCursorAdvanced(t *testing.T, root string, next int64) {
	t.Helper()
	store := coord.NewStore(root)
	if unread, err := store.ReadUnread("@reader"); err != nil || len(unread) != 0 {
		t.Fatalf("saved cursor replayed messages: %+v, %v", unread, err)
	}
	sent, err := store.SendMessage(subagents.Message{From: "author", To: "@reader", Text: "last"})
	if err != nil || sent.Seq != next {
		t.Fatalf("SendMessage after reopen = %+v, %v; want sequence %d", sent, err, next)
	}
	unread, err := store.ReadUnread("@reader")
	if err != nil || len(unread) != 1 || unread[0].ID != sent.ID {
		t.Fatalf("ReadUnread after send = %+v, %v", unread, err)
	}
	tail, err := store.History("@reader", 1)
	if err != nil || !reflect.DeepEqual(tail, unread) {
		t.Fatalf("History limit = %+v, %v; want %+v", tail, err, unread)
	}
}

func TestAdvisoryClaimConflictAndRelease(t *testing.T) {
	store := coord.NewStore(t.TempDir())
	first := subagents.Claim{Kind: subagents.ClaimFile, Subject: "internal/flow", Holder: "alpha"}
	if conflicts, err := store.Claim(first); err != nil || len(conflicts) != 0 {
		t.Fatalf("first Claim = %+v, %v", conflicts, err)
	}
	if conflicts, err := store.Claim(first); err != nil || len(conflicts) != 0 {
		t.Fatalf("same holder reclaim = %+v, %v", conflicts, err)
	}
	second := subagents.Claim{Kind: subagents.ClaimFile, Subject: "internal/flow/plan/parse.go", Holder: "beta"}
	conflicts, err := store.Claim(second)
	if err != nil || len(conflicts) != 1 || conflicts[0].Holder != "alpha" {
		t.Fatalf("overlapping Claim = %+v, %v", conflicts, err)
	}
	active, err := store.Active()
	if err != nil || len(active) != 2 {
		t.Fatalf("advisory conflict must retain both claims: %+v, %v", active, err)
	}
	overlaps, err := store.Overlaps([]string{"internal/flow/plan/parse.go"})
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
