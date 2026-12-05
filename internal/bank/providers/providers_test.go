package providers_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/bank/providers"
	"github.com/edotau/claude-code/internal/core/memo"
)

func TestBackendConfigDefaultsAndSecretRedaction(t *testing.T) {
	cfg := (memo.BackendConfig{
		Connection: "postgres://user:supersecret@localhost:5432/mem",
		Embedding:  memo.EmbeddingConfig{APIKey: "sk-secret-key"},
	}).WithDefaults()
	if cfg.Provider != memo.ProviderSQLite || cfg.Dimensions != 1536 || cfg.ChunkSize != 1000 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "supersecret") || strings.Contains(string(raw), "sk-secret-key") {
		t.Fatalf("JSON serialization leaked secret fields: %s", string(raw))
	}
}

func TestEmbeddersDummyOpenAIAndOllama(t *testing.T) {
	ctx := t.Context()
	dummy, err := providers.NewEmbedder(memo.EmbeddingConfig{Provider: "dummy"}, 32)
	if err != nil || dummy.Dimensions() != 32 {
		t.Fatalf("NewEmbedder(dummy) = (%v, %v)", dummy, err)
	}
	v1, err := dummy.Embed(ctx, "golang concurrency channels")
	v2, err2 := dummy.Embed(ctx, "golang concurrency channels")
	if err != nil || err2 != nil || len(v1) != 32 || v1[0] != v2[0] {
		t.Fatalf("dummy Embed mismatch: len=%d err=(%v,%v)", len(v1), err, err2)
	}
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float32{0.5, 0.5}}},
		})
	}))
	defer oaiSrv.Close()
	oai, err := providers.NewEmbedder(memo.EmbeddingConfig{
		Provider: "openai", BaseURL: oaiSrv.URL + "/v1", APIKey: "test-key",
	}, 2)
	if err != nil {
		t.Fatal(err)
	}
	vecs, err := oai.EmbedBatch(ctx, []string{"hello"})
	if err != nil || len(vecs) != 1 || len(vecs[0]) != 2 || vecs[0][0] != 0.5 {
		t.Fatalf("openai EmbedBatch = (%v, %v)", vecs, err)
	}
	verifyOllamaEmbedder(t)
}

func verifyOllamaEmbedder(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embeddings" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float32{0.25, 0.75}})
	}))
	defer srv.Close()
	emb, err := providers.NewEmbedder(memo.EmbeddingConfig{Provider: "ollama", BaseURL: srv.URL}, 2)
	if err != nil {
		t.Fatal(err)
	}
	vec, err := emb.Embed(t.Context(), "hi")
	if err != nil || len(vec) != 2 || vec[1] != 0.75 {
		t.Fatalf("ollama Embed = (%v, %v)", vec, err)
	}
}

func TestChromemInMemoryAndPersistentRAG(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "chromem")
	cfg := memo.BackendConfig{
		Provider:   memo.ProviderChromem,
		Connection: dir,
		Dimensions: 64,
		ChunkSize:  40,
		Documents:  memo.DocumentConfig{AutoChunk: true},
	}
	be, err := providers.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open(chromem): %v", err)
	}
	if err := be.Remember(ctx, "s1", memo.Entry{Title: "DB", Body: "pgvector cosine index"}); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	if err := be.IngestDocument(ctx, memo.Document{
		ID: "doc1", Title: "Guide", Source: "docs/rag.md", Type: memo.DocMarkdown, Tags: []string{"rag"},
		Content: "Semantic search retrieves relevant architecture notes across repositories and sessions.",
	}); err != nil {
		t.Fatalf("IngestDocument: %v", err)
	}
	_ = be.AddMessage(ctx, "s1", "user", "how does rag work?")
	rag, err := be.BuildContext(ctx, "semantic search architecture", memo.ContextConfig{
		SessionID: "s1", MaxTokens: 500, HistoryLimit: 5, IncludeSources: true,
	})
	if err != nil || len(rag.Knowledge) == 0 || len(rag.Personal) == 0 || len(rag.ChatHistory) != 1 || len(rag.Sources) == 0 {
		t.Fatalf("BuildContext = (%+v, %v)", rag, err)
	}
	_ = be.Close()
	// Reopen persistent directory and verify knowledge persisted across instances.
	reopened, err := providers.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("reopen chromem: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	hits, err := reopened.SearchKnowledge(ctx, "semantic search", memo.SearchConfig{Tags: []string{"rag"}})
	if err != nil || len(hits) == 0 {
		t.Fatalf("reopened SearchKnowledge = (%+v, %v)", hits, err)
	}
	if err := reopened.ClearSession(ctx, "s1"); err != nil {
		t.Fatalf("ClearSession: %v", err)
	}
}

func TestFactorySQLiteMemoryAndPgVectorValidation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	sq, err := providers.Open(ctx, memo.BackendConfig{
		Provider:   memo.ProviderSQLite,
		MemoryDir:  filepath.Join(root, "memory"),
		Connection: filepath.Join(root, "state", "memory.db"),
	})
	if err != nil {
		t.Fatalf("Open(sqlite): %v", err)
	}
	defer func() { _ = sq.Close() }()
	if err := sq.Remember(ctx, "s1", memo.Entry{Title: "Note", Body: "sqlite backend works"}); err != nil {
		t.Fatalf("sqlite Remember: %v", err)
	}
	res, err := sq.Recall(ctx, memo.RecallRequest{Query: "sqlite backend", SessionID: "s1"})
	if err != nil || len(res.Hits) != 1 {
		t.Fatalf("sqlite Recall = (%+v, %v)", res, err)
	}
	if _, err := providers.Open(ctx, memo.BackendConfig{Provider: "unknown"}); err == nil {
		t.Fatal("Open(unknown) succeeded, want error")
	}
	if _, err := providers.ParsePoolConfig(""); err == nil {
		t.Fatal("ParsePoolConfig('') succeeded, want error")
	}
	if pc, err := providers.ParsePoolConfig("postgres://user:pass@localhost:5432/mem"); err != nil || pc.MaxConns != 25 {
		t.Fatalf("ParsePoolConfig valid = (%+v, %v)", pc, err)
	}
	ddl := providers.SchemaSQL(768)
	if len(ddl) < 5 || !strings.Contains(ddl[1], "vector(768)") {
		t.Fatalf("SchemaSQL(768) unexpected: %v", ddl)
	}
}
