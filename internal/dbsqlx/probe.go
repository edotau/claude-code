package dbsqlx

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const localProbeTimeout = 250 * time.Millisecond

var embedModelHints = []string{"qwen", "jev", "embed", "nomic", "bge", "mxbai"}

// ProbeLocalEmbedder resolves an explicit CLAUDE_EMBED_* config or probes local Magnitude, Ollama, and llama.cpp
// loopback endpoints for a running embedding model (preferring qwen/jev/embed ids) with lazy dimension inference.
func ProbeLocalEmbedder(ctx context.Context) (memo.Embedder, memo.EmbeddingConfig, bool) {
	if prov := strings.TrimSpace(os.Getenv("CLAUDE_EMBED_PROVIDER")); prov != "" {
		cfg := memo.EmbeddingConfig{
			Provider: prov,
			BaseURL:  strings.TrimSpace(os.Getenv("CLAUDE_EMBED_BASE_URL")),
			Model:    strings.TrimSpace(os.Getenv("CLAUDE_EMBED_MODEL")),
			APIKey:   strings.TrimSpace(os.Getenv("CLAUDE_EMBED_API_KEY")),
		}
		emb, err := NewEmbedder(cfg, 0)
		return emb, cfg, err == nil
	}
	if _, active := proc.ActiveTrainingHold(proc.TrainingHoldPath(paths.StateDir())); active {
		return nil, memo.EmbeddingConfig{}, false
	}
	client := httpx.NewClient(httpx.Options{Timeout: localProbeTimeout})
	for _, base := range openAIProbeBases() {
		if model, ok := probeOpenAIModels(ctx, client, base); ok {
			cfg := memo.EmbeddingConfig{Provider: "openai-compatible", BaseURL: base, Model: model}
			emb, err := NewEmbedder(cfg, 0)
			if err == nil {
				return emb, cfg, true
			}
		}
	}
	for _, base := range ollamaProbeBases() {
		if model, ok := probeOllamaTags(ctx, client, base); ok {
			cfg := memo.EmbeddingConfig{Provider: "ollama", BaseURL: base, Model: model}
			emb, err := NewEmbedder(cfg, 0)
			if err == nil {
				return emb, cfg, true
			}
		}
	}
	return nil, memo.EmbeddingConfig{}, false
}

func openAIProbeBases() []string {
	var out []string
	for _, env := range []string{"CLAUDE_EMBED_BASE_URL", "MAGNITUDE_BASE_URL"} {
		if v := strings.TrimRight(strings.TrimSpace(os.Getenv(env)), "/"); v != "" {
			out = append(out, v)
		}
	}
	return append(out, "http://127.0.0.1:8080/v1", "http://127.0.0.1:1234/v1", "http://127.0.0.1:11434/v1")
}

func ollamaProbeBases() []string {
	var out []string
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("OLLAMA_HOST")), "/"); v != "" {
		if !strings.Contains(v, "://") {
			v = "http://" + v
		}
		out = append(out, v)
	}
	return append(out, defaultOllamaBaseURL)
}

func probeOpenAIModels(ctx context.Context, client *http.Client, base string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", false
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.Data) == 0 {
		return "", false
	}
	ids := make([]string, len(body.Data))
	for i, m := range body.Data {
		ids[i] = m.ID
	}
	return pickEmbedModel(ids)
}

func probeOllamaTags(ctx context.Context, client *http.Client, base string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/tags", nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", false
	}
	var body struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.Models) == 0 {
		return "", false
	}
	ids := make([]string, len(body.Models))
	for i, m := range body.Models {
		ids[i] = m.Name
	}
	return pickEmbedModel(ids)
}

func pickEmbedModel(ids []string) (string, bool) {
	for _, hint := range embedModelHints {
		for _, id := range ids {
			if strings.Contains(strings.ToLower(id), hint) {
				return id, true
			}
		}
	}
	return "", false
}

// SemanticRank ingests docs into a dbsqlx backend configured by cfg (defaulting to in-memory chromem) and returns
// ordered doc IDs ranked by semantic similarity for RRF fusion in bank.Store.Recall.
func SemanticRank(ctx context.Context, cfg memo.BackendConfig, docs []memo.Document, query string, limit int) ([]string, error) {
	if strings.TrimSpace(query) == "" || len(docs) == 0 {
		return nil, nil
	}
	if cfg.Provider == "" {
		cfg.Provider = memo.ProviderChromem
		cfg.Connection = "memory"
	}
	if limit <= 0 {
		limit = 10
	}
	be, err := Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = be.Close() }()
	if err := be.IngestDocuments(ctx, docs); err != nil {
		return nil, err
	}
	hits, err := be.SearchKnowledge(ctx, query, memo.SearchConfig{Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.DocumentID != "" {
			out = append(out, h.DocumentID)
		}
	}
	return out, nil
}
