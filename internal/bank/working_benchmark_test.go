package bank

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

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
	for b.Loop() {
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
