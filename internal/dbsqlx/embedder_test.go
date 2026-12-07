package dbsqlx_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/dbsqlx"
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
	dummy, err := dbsqlx.NewEmbedder(memo.EmbeddingConfig{Provider: "dummy"}, 32)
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
	oai, err := dbsqlx.NewEmbedder(memo.EmbeddingConfig{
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
	emb, err := dbsqlx.NewEmbedder(memo.EmbeddingConfig{Provider: "ollama", BaseURL: srv.URL}, 2)
	if err != nil {
		t.Fatal(err)
	}
	vec, err := emb.Embed(t.Context(), "hi")
	if err != nil || len(vec) != 2 || vec[1] != 0.75 {
		t.Fatalf("ollama Embed = (%v, %v)", vec, err)
	}
}
