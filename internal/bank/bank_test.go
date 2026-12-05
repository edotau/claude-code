package bank

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
)

const linkedNote = "---\nname: Cache\ndescription: Cache contracts\nmetadata:\n" +
	"  type: reference\n  repo: alpha\n  project: runtime\n  tags: [storage]\n" +
	"  keywords: [Cache, FAST]\n  pinned: true\n  about: [pkg:internal/cache]\n---\n" +
	"[[Design|label]] [[Design#details]] [guide](guide.md)\n" +
	"`file:internal/cache/cache.go` `sym:internal/cache.Load` `pkg:internal/cache`\n" +
	"`file:line` `sym:<pkg>.<Name>`\n```text\n[[Ignored]] `file:ignored.go`\n```\n"

func newBank(t *testing.T) *Store {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), dir, filepath.Join(root, "state", "memory", "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func putNote(t *testing.T, s *Store, name, text string) {
	t.Helper()
	file := filepath.Join(s.Dir(), filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	stampFile(t, file)
}

func stampFile(t *testing.T, file string) time.Time {
	t.Helper()
	at := time.Unix(946684800, 0)
	if err := os.Chtimes(file, at, at); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

func reindexBank(t *testing.T, s *Store, scanned, changed, moved, removed int) {
	t.Helper()
	stats, err := s.Reindex(t.Context())
	if err != nil || stats.Busy || stats.Scanned != scanned || stats.Changed != changed ||
		stats.Moved != moved || stats.Removed != removed {
		t.Fatalf("Reindex = %+v, err=%v; want scanned/changed/moved/removed=%d/%d/%d/%d",
			stats, err, scanned, changed, moved, removed)
	}
}

func bankInt(t *testing.T, s *Store, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func indexText(t *testing.T, s *Store, wantChanged bool) string {
	t.Helper()
	changed, err := s.WriteIndex(t.Context(), 0)
	if err != nil || changed != wantChanged {
		t.Fatalf("WriteIndex = %t, %v; want changed=%t", changed, err, wantChanged)
	}
	data, err := os.ReadFile(filepath.Join(s.Dir(), IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFrontmatterLinksAndRecordFingerprints(t *testing.T) {
	s := newBank(t)
	putNote(t, s, "notes/cache.md", linkedNote)
	info, err := os.Stat(filepath.Join(s.Dir(), "notes", "cache.md"))
	if err != nil {
		t.Fatal(err)
	}
	n := parseNote("notes/cache.md", []byte(linkedNote), info)
	want := memo.Frontmatter{Name: "Cache", Description: "Cache contracts", Type: memo.NoteReference,
		Repo: "alpha", Project: "runtime", Tags: []string{"storage"}, Keywords: []string{"Cache", "FAST"},
		Extra: map[string]string{"pinned": "true"}}
	if !reflect.DeepEqual(n.Frontmatter, want) || n.kind != kindNote || strings.Contains(n.Body, "metadata:") {
		t.Fatalf("parsed note = %+v", n)
	}
	if !reflect.DeepEqual(n.WikiLinks, []string{"Design", "notes/guide.md"}) || len(n.CodeLinks) != 3 {
		t.Fatalf("wiki=%v, code=%v", n.WikiLinks, n.CodeLinks)
	}
	refs := map[string]bool{}
	for _, link := range n.CodeLinks {
		refs[link.String()] = true
		if link.SourceDoc != n.ID || link.Line <= 0 {
			t.Errorf("citation lost source: %+v", link)
		}
	}
	if !reflect.DeepEqual(refs, map[string]bool{"file:internal/cache/cache.go": true,
		"pkg:internal/cache": true, "sym:internal/cache.Load": true}) || len(n.Scopes) != 4 {
		t.Fatalf("refs=%v, scopes=%v", refs, n.Scopes)
	}
	for _, path := range []string{"reports/run.md", "archive/old.md"} {
		putNote(t, s, path, "# Cache record\n[[Design]] `file:internal/cache/cache.go`\n")
	}
	reindexBank(t, s, 3, 3, 0, 0)
	for query, want := range map[string]int64{
		"SELECT count(*) FROM docs WHERE kind = 'record' AND hash <> '' AND size > 0": 2,
		"SELECT count(*) FROM docs_fts":                                               1,
		"SELECT count(*) FROM links":                                                  5,
		"SELECT count(*) FROM doc_scopes":                                             4,
		"SELECT pinned FROM docs WHERE path = 'notes/cache.md'":                       1,
	} {
		if got := bankInt(t, s, query); got != want {
			t.Errorf("%s = %d, want %d", query, got, want)
		}
	}
}

func TestReindexMovePreservesRowAndMetadata(t *testing.T) {
	s := newBank(t)
	putNote(t, s, "cache.md", linkedNote)
	reindexBank(t, s, 1, 1, 0, 0)
	reindexBank(t, s, 1, 0, 0, 0)
	id := bankInt(t, s, "SELECT id FROM docs WHERE path = 'cache.md'")
	err := s.SetScope(t.Context(), memo.DocScope{DocID: "cache.md", Kind: memo.ScopeKeyword,
		Value: "manual-context", Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(s.Dir(), "cache.md"), filepath.Join(s.Dir(), "moved.md")); err != nil {
		t.Fatal(err)
	}
	reindexBank(t, s, 1, 1, 1, 0)
	if got := bankInt(t, s, "SELECT id FROM docs WHERE path = 'moved.md'"); got != id {
		t.Fatalf("move replaced row %d with %d", id, got)
	}
	if got := bankInt(t, s, `SELECT count(*) FROM doc_scopes WHERE doc = 'moved.md'
		AND scope_kind = 'keyword' AND scope_val = 'manual-context' AND source = 'manual'`); got != 1 {
		t.Fatal("move lost manually attached scope")
	}
	if bankInt(t, s, "SELECT count(*) FROM links WHERE doc = 'moved.md'") != 5 ||
		bankInt(t, s, "SELECT count(*) FROM docs WHERE path = 'cache.md'") != 0 {
		t.Fatal("move lost links or retained the old path")
	}
	text := indexText(t, s, true)
	if !strings.Contains(text, "[Cache](moved.md) — Cache contracts") || strings.Contains(text, "(cache.md)") {
		t.Fatalf("moved index = %s", text)
	}
	reindexBank(t, s, 1, 0, 0, 0)
}

func TestReindexDeletesBothEqualContentNotes(t *testing.T) {
	s := newBank(t)
	for _, name := range []string{"first.md", "second.md"} {
		putNote(t, s, name, linkedNote)
	}
	putNote(t, s, "keep.md", "---\nname: Keep\ndescription: survives\n---\nUnrelated.\n")
	reindexBank(t, s, 3, 3, 0, 0)
	before := indexText(t, s, true)
	for _, name := range []string{"first.md", "second.md"} {
		if !strings.Contains(before, "("+name+")") {
			t.Fatalf("initial index omitted %s: %s", name, before)
		}
		if err := os.Remove(filepath.Join(s.Dir(), name)); err != nil {
			t.Fatal(err)
		}
	}
	// Astra M4: a hash may own multiple vanished paths; deleting just one leaves a ghost note.
	reindexBank(t, s, 1, 0, 0, 2)
	if bankInt(t, s, "SELECT count(*) FROM docs") != 1 ||
		bankInt(t, s, "SELECT count(*) FROM docs WHERE path IN ('first.md', 'second.md')") != 0 ||
		bankInt(t, s, "SELECT count(*) FROM docs_fts") != 1 ||
		bankInt(t, s, "SELECT count(*) FROM links") != 0 || bankInt(t, s, "SELECT count(*) FROM doc_scopes") != 0 {
		t.Fatal("deleted equal-content notes left rows, search text, links or scopes")
	}
	want := "# Memory\n\n## Global\n\n- [Keep](keep.md) — survives\n"
	if got := indexText(t, s, true); got != want {
		t.Fatalf("index after deletion = %q, want %q", got, want)
	}
}

type memoryResolver map[string]bool

func (r memoryResolver) Resolve(_ context.Context, _ string, ref string) (graph.Node, bool) {
	return graph.Node{ID: graph.NodeID(ref)}, r[ref]
}

func recallNote(repo, body string) string {
	return "---\nname: Cache\ndescription: Cache guidance\nmetadata:\n  repo: " + repo + "\n---\n" + body + "\n"
}

func TestRecallFusesTextScopeAndCodeLinks(t *testing.T) {
	s := newBank(t)
	links := "`file:internal/cache/cache.go` `pkg:internal/cache` `sym:internal/cache.Load`"
	putNote(t, s, "best.md", recallNote("alpha", links))
	putNote(t, s, "text.md", recallNote("", "Cache guidance"))
	putNote(t, s, "other.md", recallNote("beta", links))
	putNote(t, s, "stale.md", recallNote("alpha", "`sym:internal/cache.Missing`"))
	reindexBank(t, s, 4, 4, 0, 0)
	resolver := memoryResolver{"file:internal/cache/cache.go": true, "pkg:internal/cache": true, "sym:internal/cache.Load": true}
	stale, err := s.MarkStale(t.Context(), resolver, s.Dir())
	if err != nil || len(stale) != 1 || stale[0].Path != "stale.md" {
		t.Fatalf("MarkStale = %+v, %v", stale, err)
	}
	req := memo.RecallRequest{Query: "cache", Repo: "alpha", ActivePaths: []string{"internal/cache/cache.go"},
		ActiveSymbols: []graph.NodeID{"sym:internal/cache.Load"}, Limit: 10}
	res, err := s.Recall(t.Context(), req)
	if err != nil || len(res.Hits) != 2 || res.Hits[0].Path != "best.md" || res.Hits[1].Path != "text.md" {
		t.Fatalf("Recall = %+v, %v", res, err)
	}
	best, text := res.Hits[0], res.Hits[1]
	if best.Score <= text.Score || best.LexScore <= 0 || best.GraphScore <= 0 || best.ScopeScore <= 0 ||
		len(best.MatchedLinks) != 3 || text.LexScore <= 0 || text.GraphScore != 0 || text.ScopeScore != 0 {
		t.Fatalf("fusion scores: best=%+v, text=%+v", best, text)
	}
	req.IncludeStale = true
	res, err = s.Recall(t.Context(), req)
	if err != nil || len(res.Hits) != 3 {
		t.Fatalf("Recall including stale = %+v, %v", res, err)
	}
	for _, hit := range res.Hits {
		if hit.Path == "other.md" || hit.Stale != (hit.Path == "stale.md") {
			t.Errorf("repo/staleness filter: %+v", hit)
		}
	}
}

func TestCheckStaleAndNotesFor(t *testing.T) {
	s := newBank(t)
	putNote(t, s, "cites.md", recallNote("alpha", "[[Design]] `file:internal/cache/cache.go` `sym:internal/cache.Load`"))
	reindexBank(t, s, 1, 1, 0, 0)
	resolver := memoryResolver{"file:internal/cache/cache.go": true}
	stale, err := s.MarkStale(t.Context(), resolver, s.Dir())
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
	if stale, err := s.MarkStale(t.Context(), resolver, s.Dir()); err != nil || len(stale) != 0 {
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
	entry := memo.Entry{Title: "Round 1 Finding", Body: "Fixed deadlock in scheduler.go", Path: "internal/flow/order/scheduler.go"}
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

func TestWriteIndexRepoSectionsAndNoRewrite(t *testing.T) {
	s := newBank(t)
	for _, repo := range []string{"zeta", "alpha", ""} {
		name := repo
		if name == "" {
			name = "global"
		}
		putNote(t, s, name+".md", recallNote(repo, "Guidance"))
	}
	reindexBank(t, s, 3, 3, 0, 0)
	want := "# Memory\n\n## Global\n\n- [Cache](global.md) — Cache guidance\n" +
		"\n## alpha\n\n- [Cache](alpha.md) — Cache guidance\n\n## zeta\n\n- [Cache](zeta.md) — Cache guidance\n"
	if got := indexText(t, s, true); got != want {
		t.Fatalf("repo-sectioned index = %q, want %q", got, want)
	}
	file := filepath.Join(s.Dir(), IndexFile)
	stamp := stampFile(t, file)
	if got := indexText(t, s, false); got != want {
		t.Fatalf("second render changed: %q", got)
	}
	info, err := os.Stat(file)
	if err != nil || !info.ModTime().Equal(stamp) {
		t.Fatalf("unchanged MEMORY.md was rewritten: %v", err)
	}
	reindexBank(t, s, 3, 0, 0, 0) // MEMORY.md is generated output, never another indexed note.
}

func BenchmarkRecall(b *testing.B) {
	ctx := b.Context()
	root := b.TempDir()
	memDir := filepath.Join(root, "memory")
	dbPath := filepath.Join(root, "state", "memory", "memory.db")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		b.Fatal(err)
	}
	rw, err := Open(ctx, memDir, dbPath)
	if err != nil {
		b.Fatal(err)
	}
	for i := range 20 {
		name := filepath.Join(memDir, "note-"+string(rune('a'+i))+".md")
		body := recallNote("alpha", "Cache guidance and recall performance notes for workflow execution.")
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := rw.Reindex(ctx); err != nil {
		b.Fatal(err)
	}
	_ = rw.Close()
	ro, err := OpenReadOnlyContext(ctx, memDir, dbPath)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	wm := NewWorkingMemory(ro, filepath.Join(root, "sessions"))
	for i := range 5 {
		if err := wm.Remember(ctx, "bench-session", memo.Entry{
			Title: "Session cache note", Body: "working memory cache entry " + string(rune('0'+i)),
		}); err != nil {
			b.Fatal(err)
		}
	}
	req := memo.RecallRequest{Query: "cache", Repo: "alpha", SessionID: "bench-session", Limit: 10}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := wm.Recall(ctx, req)
		if err != nil || !hasSessionHit(res.Hits) {
			b.Fatalf("Recall: hits=%d session hit=%t err=%v", len(res.Hits), hasSessionHit(res.Hits), err)
		}
	}
}

func hasSessionHit(hits []memo.RecallHit) bool {
	for _, h := range hits {
		if h.SessionScore > 0 {
			return true
		}
	}
	return false
}
