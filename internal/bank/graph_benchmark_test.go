package bank

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

// openBenchGraphBank seeds a realistic bank: 150 active notes with wikilinks/code links plus 1,500 archive records
// so full-table scans over docs immediately show up in benchmark latency and allocations.
func openBenchGraphBank(b *testing.B) *Store {
	b.Helper()
	ctx := b.Context()
	root := b.TempDir()
	memDir := filepath.Join(root, "memory")
	dbPath := filepath.Join(root, "state", "memory", "memory.db")
	for _, sub := range []string{"notes", "reports"} {
		if err := os.MkdirAll(filepath.Join(memDir, sub), 0o755); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 150 {
		next := fmt.Sprintf("note-%03d", (i+1)%150)
		text := fmt.Sprintf("---\nname: note-%03d\ndescription: Architecture rule %d for cache routing\n"+
			"metadata:\n  type: reference\n  repo: claude-code\n  about: [pkg:internal/pkg%d]\n---\n\n"+
			"Rule %d links [[%s]] and `file:internal/pkg%d/file.go`.\n", i, i, i%20, i, next, i%20)
		if err := os.WriteFile(filepath.Join(memDir, "notes", fmt.Sprintf("note-%03d.md", i)), []byte(text), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 1500 {
		text := fmt.Sprintf("# Report %d\n\nArchived report body.\n", i)
		if err := os.WriteFile(filepath.Join(memDir, "reports", fmt.Sprintf("rep-%04d.md", i)), []byte(text), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	rw, err := Open(ctx, memDir, dbPath)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := rw.Reindex(ctx); err != nil {
		b.Fatal(err)
	}
	_ = rw.Close()
	ro, err := OpenReadOnlyContext(ctx, memDir, dbPath)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ro.Close() })
	return ro
}

func BenchmarkRecallWithGraphAndRecords(b *testing.B) {
	ro := openBenchGraphBank(b)
	req := memo.RecallRequest{Query: "cache routing architecture", Repo: "claude-code", Limit: 5}
	b.ReportAllocs()
	for b.Loop() {
		res, err := ro.Recall(b.Context(), req)
		if err != nil || len(res.Hits) == 0 {
			b.Fatalf("Recall: hits=%d err=%v", len(res.Hits), err)
		}
	}
}

func BenchmarkRecallCodeToolMiss(b *testing.B) {
	ro := openBenchGraphBank(b)
	req := memo.RecallRequest{
		Repo: "claude-code", ActivePaths: []string{"internal/unlinked/file.go"}, Limit: 5,
		Weights: memo.RecallWeights{Scope: -1, Recency: -1},
	}
	b.ReportAllocs()
	for b.Loop() {
		res, err := ro.Recall(b.Context(), req)
		if err != nil || len(res.Hits) != 0 {
			b.Fatalf("Recall miss: hits=%d err=%v", len(res.Hits), err)
		}
	}
}

func BenchmarkRecallCodeToolHit(b *testing.B) {
	ro := openBenchGraphBank(b)
	req := memo.RecallRequest{
		Repo: "claude-code", ActivePaths: []string{"internal/pkg0/file.go"}, Limit: 5,
		Weights: memo.RecallWeights{Scope: -1, Recency: -1},
	}
	b.ReportAllocs()
	for b.Loop() {
		res, err := ro.Recall(b.Context(), req)
		if err != nil || len(res.Hits) == 0 {
			b.Fatalf("Recall hit: hits=%d err=%v", len(res.Hits), err)
		}
	}
}

func BenchmarkRepoStaleCount(b *testing.B) {
	ro := openBenchGraphBank(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ro.RepoStaleCount(b.Context(), "claude-code"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIndexWithNoteGraph(b *testing.B) {
	ro := openBenchGraphBank(b)
	b.ReportAllocs()
	for b.Loop() {
		idx, err := ro.Index(b.Context())
		if err != nil || len(idx.Sections) == 0 {
			b.Fatalf("Index: sections=%d err=%v", len(idx.Sections), err)
		}
	}
}

func openBenchRWBank(b *testing.B) *Store {
	b.Helper()
	ctx := b.Context()
	root := b.TempDir()
	memDir := filepath.Join(root, "memory")
	dbPath := filepath.Join(root, "state", "memory", "memory.db")
	for _, sub := range []string{"notes", "handoffs"} {
		if err := os.MkdirAll(filepath.Join(memDir, sub), 0o755); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 150 {
		next := fmt.Sprintf("note-%03d", (i+1)%150)
		text := fmt.Sprintf("---\nname: note-%03d\ndescription: Architecture rule %d for cache routing\n"+
			"metadata:\n  type: reference\n  repo: claude-code\n  about: [pkg:internal/pkg%d]\n---\n\n"+
			"Rule %d links [[%s]] and `file:internal/pkg%d/file.go`.\n", i, i, i%20, i, next, i%20)
		if err := os.WriteFile(filepath.Join(memDir, "notes", fmt.Sprintf("note-%03d.md", i)), []byte(text), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 400 {
		text := fmt.Sprintf("# Handoff %d\n\nSession summary.\n", i)
		if err := os.WriteFile(filepath.Join(memDir, "handoffs", fmt.Sprintf("h-%04d.md", i)), []byte(text), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	rw, err := Open(ctx, memDir, dbPath)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := rw.Reindex(ctx); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = rw.Close() })
	return rw
}

func BenchmarkReindexUnchanged(b *testing.B) {
	rw := openBenchRWBank(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := rw.Reindex(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWriteIndex(b *testing.B) {
	rw := openBenchRWBank(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := rw.WriteIndex(b.Context(), DefaultIndexRows); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkApplyUpsert(b *testing.B) {
	rw := openBenchRWBank(b)
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		i++
		note := memo.Note{
			Path: "notes/bench-upsert.md",
			Frontmatter: memo.Frontmatter{
				Name:        "bench-upsert",
				Description: fmt.Sprintf("Benchmarked note revision %d", i),
				Type:        memo.NoteReference,
				Repo:        "claude-code",
			},
			Body: fmt.Sprintf("# Bench Upsert %d\n\n- Links [[note-001]].\n", i),
		}
		if _, err := rw.Apply(b.Context(), memo.Batch{Ops: []memo.Op{{Kind: memo.OpUpsert, Note: &note}}}, DefaultIndexRows); err != nil {
			b.Fatal(err)
		}
	}
}
