package dbsqlx_test

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/dbsqlx"
)

func TestChromemInMemoryAndPersistentRAG(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "chromem")
	cfg := dbsqlx.BackendConfig{
		Provider:   dbsqlx.ProviderChromem,
		Connection: dir,
		Dimensions: 64,
		ChunkSize:  40,
		Documents:  dbsqlx.DocumentConfig{AutoChunk: true},
	}
	be, err := dbsqlx.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open(chromem): %v", err)
	}
	if err := be.Remember(ctx, "s1", memo.Entry{Title: "DB", Body: "pgvector cosine index"}); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if err := be.IngestDocument(ctx, dbsqlx.Document{
		ID: "doc1", Title: "Guide", Source: "docs/rag.md", Type: dbsqlx.DocMarkdown, Tags: []string{"rag"},
		Content: "Semantic search retrieves relevant architecture notes across repositories and sessions.",
	}); err != nil {
		t.Fatalf("IngestDocument: %v", err)
	}
	_ = be.AddMessage(ctx, "s1", "user", "how does rag work?")
	rag, err := be.BuildContext(ctx, "semantic search architecture", dbsqlx.ContextConfig{
		SessionID: "s1", MaxTokens: 500, HistoryLimit: 5, IncludeSources: true,
	})
	if err != nil || len(rag.Knowledge) == 0 || len(rag.Personal) == 0 || len(rag.ChatHistory) != 1 || len(rag.Sources) == 0 {
		t.Fatalf("BuildContext = (%+v, %v)", rag, err)
	}
	_ = be.Close()
	// Reopen persistent directory and verify knowledge persisted across instances.
	reopened, err := dbsqlx.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("reopen chromem: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	hits, err := reopened.SearchKnowledge(ctx, "semantic search", dbsqlx.SearchConfig{Tags: []string{"rag"}})
	if err != nil || len(hits) == 0 {
		t.Fatalf("reopened SearchKnowledge = (%+v, %v)", hits, err)
	}
	if err := reopened.ClearSession(ctx, "s1"); err != nil {
		t.Fatalf("ClearSession: %v", err)
	}
}
