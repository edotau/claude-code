package bank

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
)

func TestCheckStaleAndNotesFor(t *testing.T) {
	s := newBank(t)
	putNote(t, s, "cites.md", recallNote("alpha", "[[Design]] `file:internal/cache/cache.go` `sym:internal/cache.Load`"))
	reindexBank(t, s, 1, 1, 0, 0)
	resolver := memoryResolver{"file:internal/cache/cache.go": true}
	root := alphaRepo(t)
	stale, err := s.MarkStale(t.Context(), resolver, root)
	if err != nil || len(stale) != 2 {
		t.Fatalf("MarkStale = %+v, %v", stale, err)
	}
	missing := map[string]string{}
	for _, link := range stale {
		missing[link.Ref.String()] = link.Reason
		if link.Path != "cites.md" || !link.Ref.Stale || (link.Ref.Kind.IsCode() && link.Line <= 0) {
			t.Errorf("stale evidence = %+v", link)
		}
	}
	if !reflect.DeepEqual(missing, map[string]string{"note:Design": "no note has this name or path",
		"sym:internal/cache.Load": "not in the code graph"}) {
		t.Fatalf("stale reasons = %v", missing)
	}
	rows, err := s.NotesFor(t.Context(), []graph.NodeID{"file:internal/cache/cache.go", "sym:internal/cache.Load"})
	if err != nil || len(rows) != 1 || rows[0].Path != "cites.md" || rows[0].Name != "Cache" {
		t.Fatalf("NotesFor must deduplicate matching citations: %+v, %v", rows, err)
	}
	if count, err := s.StaleCount(t.Context()); err != nil || count != 2 {
		t.Fatalf("stored stale count = %d, %v", count, err)
	}
	resolver["sym:internal/cache.Load"] = true
	putNote(t, s, "design.md", "---\nname: Design\n---\nRestored target.\n")
	reindexBank(t, s, 2, 1, 0, 0)
	if stale, err := s.MarkStale(t.Context(), resolver, root); err != nil || len(stale) != 0 {
		t.Fatalf("repaired links still stale: %+v, %v", stale, err)
	}
	if count, err := s.StaleCount(t.Context()); err != nil || count != 0 {
		t.Fatalf("stale marks were not cleared: %d, %v", count, err)
	}
	verifyReadOnlyCheckStaleAndWorkingMemory(t, s)
}

func verifyReadOnlyCheckStaleAndWorkingMemory(t *testing.T, rw *Store) {
	t.Helper()
	ro, err := OpenReadOnly(rw.Dir(), filepath.Join(filepath.Dir(rw.Dir()), "state", "memory", "memory.db"))
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if _, err := ro.CheckStale(t.Context(), memoryResolver{}, ro.Dir()); err != nil {
		t.Fatalf("read-only CheckStale failed: %v", err)
	}
	sessionDir := filepath.Join(t.TempDir(), "sessions")
	wm := NewWorkingMemory(ro, sessionDir)
	entry := memo.Entry{Title: "Round 1 Finding", Body: "Fixed deadlock in scheduler.go", Path: "internal/workflow/scheduler.go"}
	if err := wm.Remember(t.Context(), "run-1", entry); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	wmReloaded := NewWorkingMemory(ro, sessionDir)
	res, err := wmReloaded.Recall(t.Context(), memo.RecallRequest{
		Query: "deadlock scheduler", SessionID: "run-1", MaxTokens: 50, Limit: 5,
	})
	if err != nil || len(res.Hits) == 0 || res.Hits[0].Name != "Round 1 Finding" || res.EstimatedTokens == 0 {
		t.Fatalf("WorkingMemory Recall = (%+v, %v)", res, err)
	}
	if err := wmReloaded.ClearSession(t.Context(), "run-1"); err != nil {
		t.Fatalf("ClearSession: %v", err)
	}
	after, err := wmReloaded.Recall(t.Context(), memo.RecallRequest{Query: "deadlock scheduler", SessionID: "run-1"})
	if err != nil || len(after.Hits) != 0 {
		t.Fatalf("after ClearSession hits = %+v, err=%v", after.Hits, err)
	}
	verifyApplyWeightsAndBankTools(t, rw, ro)
}

func verifyApplyWeightsAndBankTools(t *testing.T, rw, ro *Store) {
	t.Helper()
	ctx := t.Context()
	note := memo.Note{
		Frontmatter: memo.Frontmatter{Name: "Locking", Description: "Apply lock invariant", Type: memo.NoteReference, Repo: "alpha"},
		Body:        "Always hold lockBank across Apply.\n",
	}
	batch := memo.Batch{Ops: []memo.Op{{Kind: memo.OpUpsert, Path: "locking.md", Note: &note}}}
	done, err := rw.Apply(ctx, batch, 0)
	if err != nil || done.Status != "passed" {
		t.Fatalf("Apply = (%+v, %v)", done, err)
	}
	res, err := ro.Recall(ctx, memo.RecallRequest{
		Query: "lockBank Apply", Repo: "alpha", MaxTokens: 12,
		Weights: memo.RecallWeights{Lex: 2.0, Scope: 1.5},
	})
	if err != nil || res.EstimatedTokens > 12 {
		t.Fatalf("Recall MaxTokens/Weights = (%+v, %v)", res, err)
	}
	wm := NewWorkingMemory(ro, "")
	remTool := NewRememberTool(func(context.Context) memo.WorkingStore { return wm })
	if out, err := remTool.Call(ctx, map[string]any{
		"session_id": "s1", "title": "Stage1", "body": "Captured apply lock check",
	}); err != nil || out["remembered"] != true {
		t.Fatalf("RememberTool = (%v, %v)", out, err)
	}
	recTool := NewRecallTool(func(context.Context) memo.Store { return wm })
	if out, err := recTool.Call(ctx, map[string]any{
		"query": "apply lock", "session_id": "s1", "max_tokens": 200,
	}); err != nil || len(out["hits"].([]any)) == 0 {
		t.Fatalf("RecallTool = (%v, %v)", out, err)
	}
	staleTool := NewStaleTool(func(context.Context) memo.Store { return ro })
	if out, err := staleTool.Call(ctx, map[string]any{"repo": "alpha"}); err != nil || out["stale_count"].(int) != 0 {
		t.Fatalf("StaleTool = (%v, %v)", out, err)
	}
	verifyReadOnlyGuardsParallelAndForks(t, ro)
}

func verifyReadOnlyGuardsParallelAndForks(t *testing.T, ro *Store) {
	t.Helper()
	ctx := t.Context()
	if _, err := ro.MarkStale(ctx, memoryResolver{}, ro.Dir()); !errors.Is(err, ErrReadOnlyStore) {
		t.Fatalf("ro.MarkStale err = %v, want ErrReadOnlyStore", err)
	}
	if _, err := ro.Apply(ctx, memo.Batch{}, 0); !errors.Is(err, ErrReadOnlyStore) {
		t.Fatalf("ro.Apply err = %v, want ErrReadOnlyStore", err)
	}
	res, err := ro.Recall(ctx, memo.RecallRequest{
		Query: "lockBank", Repo: "alpha", Weights: memo.RecallWeights{Recency: -1},
	})
	if err != nil || len(res.Hits) == 0 || res.Hits[0].RecencyScore != 0 {
		t.Fatalf("disabled recency Recall = (%+v, %v)", res.Hits, err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := ro.Recall(ctx, memo.RecallRequest{Query: "lockBank", Repo: "alpha"}); err != nil {
				t.Errorf("concurrent Recall: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := ro.CheckStale(ctx, memoryResolver{}, ro.Dir()); err != nil {
				t.Errorf("concurrent CheckStale: %v", err)
			}
		}()
	}
	wg.Wait()
	verifySessionForkIsolation(t, ro)
}

func verifySessionForkIsolation(t *testing.T, ro *Store) {
	t.Helper()
	ctx := t.Context()
	wm := NewWorkingMemory(ro, "")
	if err := wm.Remember(ctx, "", memo.Entry{Body: "x"}); !errors.Is(err, ErrEmptySessionID) {
		t.Fatalf("empty session Remember = %v, want ErrEmptySessionID", err)
	}
	if err := wm.Remember(ctx, "parent", memo.Entry{Title: "P", Body: "parentnote"}); err != nil {
		t.Fatal(err)
	}
	if err := wm.ForkSession("parent", "child-a"); err != nil {
		t.Fatal(err)
	}
	if err := wm.ForkSession("parent", "child-b"); err != nil {
		t.Fatal(err)
	}
	_ = wm.Remember(ctx, "child-a", memo.Entry{Title: "A", Body: "anote"})
	_ = wm.Remember(ctx, "child-b", memo.Entry{Title: "B", Body: "bnote"})
	resB, _ := wm.Recall(ctx, memo.RecallRequest{Query: "anote", SessionID: "child-b"})
	if len(resB.Hits) != 0 {
		t.Fatalf("child-b saw sibling child-a write: %+v", resB.Hits)
	}
	resA, _ := wm.Recall(ctx, memo.RecallRequest{Query: "parentnote", SessionID: "child-a"})
	if len(resA.Hits) == 0 {
		t.Fatal("child-a did not inherit parent working memory")
	}
	if err := wm.CommitSession(ctx, "child-a", "parent"); err != nil {
		t.Fatal(err)
	}
	_ = wm.ClearSession(ctx, "child-b")
	resP, _ := wm.Recall(ctx, memo.RecallRequest{Query: "anote", SessionID: "parent"})
	resDropped, _ := wm.Recall(ctx, memo.RecallRequest{Query: "bnote", SessionID: "parent"})
	if len(resP.Hits) == 0 || len(resDropped.Hits) != 0 {
		t.Fatalf("commit/discard mismatch: committed=%d dropped=%d", len(resP.Hits), len(resDropped.Hits))
	}
}

func TestOpenReadOnlyContextBatchCommitAndEviction(t *testing.T) {
	s := newBank(t)
	dbPath := filepath.Join(filepath.Dir(s.Dir()), "state", "memory", "memory.db")
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := OpenReadOnlyContext(canceledCtx, s.Dir(), dbPath); err == nil {
		t.Fatal("OpenReadOnlyContext with canceled ctx succeeded, want error")
	}
	ro, err := OpenReadOnlyContext(t.Context(), s.Dir(), dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnlyContext: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if empty, err := ro.Recall(t.Context(), memo.RecallRequest{}); err != nil || len(empty.Hits) != 0 {
		t.Fatalf("empty Recall = (%+v, %v)", empty, err)
	}
	sessionDir := filepath.Join(t.TempDir(), "sessions")
	wm := NewWorkingMemory(ro, sessionDir)
	if err := wm.ForkSession("p1", "c1"); err != nil {
		t.Fatal(err)
	}
	_ = wm.Remember(t.Context(), "c1", memo.Entry{Title: "E1", Body: "batchone"})
	_ = wm.Remember(t.Context(), "c1", memo.Entry{Title: "E2", Body: "batchtwo"})
	if err := wm.CommitSession(t.Context(), "c1", "p1"); err != nil {
		t.Fatalf("CommitSession: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "c1.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child session file still exists after commit: %v", err)
	}
	reloaded := NewWorkingMemory(ro, sessionDir)
	res, err := reloaded.Recall(t.Context(), memo.RecallRequest{Query: "batchtwo", SessionID: "p1"})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("reloaded parent missed committed entry: %+v, err=%v", res, err)
	}
	// Resuming the same session in a fresh WorkingMemory must generate collision-free entry IDs.
	_ = reloaded.Remember(t.Context(), "p1", memo.Entry{Title: "E3", Body: "resumedthree"})
	third := NewWorkingMemory(ro, sessionDir)
	resAll, err := third.Recall(t.Context(), memo.RecallRequest{SessionID: "p1", Limit: 10})
	if err != nil || len(resAll.Hits) != 3 {
		t.Fatalf("resumed session entries = %d (want 3, no ID collision), err=%v", len(resAll.Hits), err)
	}
	verifyWorkingMemoryEviction(t)
}

func verifyWorkingMemoryEviction(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	wm := NewWorkingMemory(nil, t.TempDir())
	wm.SetMaxSessions(2)
	// Recalling a nonexistent session must not leak metadata into loaded/loadLocks/lastUsed.
	_, _ = wm.Recall(ctx, memo.RecallRequest{Query: "missing", SessionID: "ghost"})
	if len(wm.loaded) != 0 || len(wm.loadLocks) != 0 || len(wm.lastUsed) != 0 {
		t.Fatalf("nonexistent recall leaked maps: loaded=%d locks=%d used=%d", len(wm.loaded), len(wm.loadLocks), len(wm.lastUsed))
	}
	_ = wm.Remember(ctx, "s1", memo.Entry{Body: "firstone"})
	_ = wm.Remember(ctx, "s2", memo.Entry{Body: "secondone"})
	// Touch s1 via Recall so s2 becomes the LRU victim when s3 arrives.
	if r, _ := wm.Recall(ctx, memo.RecallRequest{Query: "firstone", SessionID: "s1"}); len(r.Hits) != 1 {
		t.Fatalf("expected s1 hit before eviction, got %d", len(r.Hits))
	}
	_ = wm.Remember(ctx, "s3", memo.Entry{Body: "thirdone"})
	if _, hasS2 := wm.sessions["s2"]; hasS2 {
		t.Fatal("LRU eviction kept untouched s2 instead of evicting it")
	}
	if _, hasS1 := wm.sessions["s1"]; !hasS1 {
		t.Fatal("LRU eviction evicted recently recalled s1")
	}
}
