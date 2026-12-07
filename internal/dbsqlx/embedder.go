package dbsqlx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	defaultOpenAIBaseURL = "https://api.openai.com/v1"
	defaultOllamaBaseURL = "http://localhost:11434"
	maxEmbedRespBytes    = 8 << 20
)

// NewEmbedder constructs an embedding service for cfg (dummy, openai-compatible/qwen/jev/magnitude, or ollama).
// Passing dims <= 0 lets HTTP embedders infer vector dimensions from the first response instead of hardcoding 1536.
func NewEmbedder(cfg memo.EmbeddingConfig, dims int) (memo.Embedder, error) {
	timeout := time.Duration(cfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	batch := cfg.MaxBatchSize
	if batch <= 0 {
		batch = 100
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "", "dummy", "local":
		if dims <= 0 {
			dims = 1536
		}
		return dummyEmbedder{dims: dims}, nil
	case "openai", "openai-compatible", "databricks", "magnitude", "qwen", "jev", "llama.cpp":
		return newOpenAIEmbedder(cfg, dims, batch, timeout), nil
	case "ollama":
		return newOllamaEmbedder(cfg, dims, timeout), nil
	default:
		return nil, fmt.Errorf("dbsqlx: unsupported embedding provider %q", cfg.Provider)
	}
}

type dummyEmbedder struct{ dims int }

func (d dummyEmbedder) Dimensions() int { return d.dims }

func (d dummyEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return hashVector(text, d.dims), nil
}

func (d dummyEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out[i] = hashVector(t, d.dims)
	}
	return out, nil
}

// hashVector maps tokenized text into a deterministic L2-normalized vector so cosine similarity never divides by zero.
func hashVector(text string, dims int) []float32 {
	vec := make([]float32, dims)
	tokens := textx.Tokenize(text)
	if len(tokens) == 0 {
		vec[0] = 1
		return vec
	}
	for _, tok := range tokens {
		h := fnv.New64a()
		_, _ = h.Write([]byte(tok))
		sum := h.Sum64()
		idx := int(sum % uint64(dims))
		sign := float32(1)
		if (sum>>63)&1 == 1 {
			sign = -1
		}
		vec[idx] += sign
	}
	normalizeL2(vec)
	return vec
}

func normalizeL2(vec []float32) {
	var norm float64
	for _, v := range vec {
		norm += float64(v) * float64(v)
	}
	if norm == 0 {
		vec[0] = 1
		return
	}
	inv := float32(1 / math.Sqrt(norm))
	for i := range vec {
		vec[i] *= inv
	}
}

type openAIEmbedder struct {
	client   *http.Client
	endpoint string
	model    string
	apiKey   string
	dims     atomic.Int64
	batch    int
}

func newOpenAIEmbedder(cfg memo.EmbeddingConfig, dims, batch int, timeout time.Duration) *openAIEmbedder {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultOpenAIBaseURL
	}
	endpoint := base
	if !strings.HasSuffix(endpoint, "/embeddings") {
		endpoint += "/embeddings"
	}
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" && base == defaultOpenAIBaseURL {
		key = strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = "text-embedding-3-small"
	}
	e := &openAIEmbedder{
		client:   httpx.NewClient(httpx.Options{Timeout: timeout}),
		endpoint: endpoint,
		model:    model,
		apiKey:   key,
		batch:    batch,
	}
	if dims > 0 {
		e.dims.Store(int64(dims))
	}
	return e
}

func (e *openAIEmbedder) Dimensions() int {
	if d := int(e.dims.Load()); d > 0 {
		return d
	}
	return 1536
}

func (e *openAIEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

func (e *openAIEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += e.batch {
		end := min(start+e.batch, len(texts))
		part, err := e.requestBatch(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, part...)
	}
	return out, nil
}

func (e *openAIEmbedder) requestBatch(ctx context.Context, texts []string) ([][]float32, error) {
	payload, err := json.Marshal(map[string]any{"model": e.model, "input": texts})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: embed request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedRespBytes))
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: read embed response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("dbsqlx: embed status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	vecs, err := decodeOpenAIEmbeddings(raw, len(texts))
	if err == nil && len(vecs) > 0 && len(vecs[0]) > 0 {
		e.dims.CompareAndSwap(0, int64(len(vecs[0])))
	}
	return vecs, err
}

func decodeOpenAIEmbeddings(raw []byte, want int) ([][]float32, error) {
	var body struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("dbsqlx: decode embed response: %w", err)
	}
	if len(body.Data) != want {
		return nil, fmt.Errorf("dbsqlx: expected %d embeddings, got %d", want, len(body.Data))
	}
	out := make([][]float32, want)
	for i, item := range body.Data {
		idx := item.Index
		if idx < 0 || idx >= want {
			idx = i
		}
		out[idx] = item.Embedding
	}
	return out, nil
}

type ollamaEmbedder struct {
	client   *http.Client
	endpoint string
	model    string
	dims     atomic.Int64
}

func newOllamaEmbedder(cfg memo.EmbeddingConfig, dims int, timeout time.Duration) *ollamaEmbedder {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultOllamaBaseURL
	}
	endpoint := base
	if !strings.HasSuffix(endpoint, "/api/embeddings") {
		endpoint += "/api/embeddings"
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = "nomic-embed-text"
	}
	e := &ollamaEmbedder{
		client:   httpx.NewClient(httpx.Options{Timeout: timeout}),
		endpoint: endpoint,
		model:    model,
	}
	if dims > 0 {
		e.dims.Store(int64(dims))
	}
	return e
}

func (e *ollamaEmbedder) Dimensions() int {
	if d := int(e.dims.Load()); d > 0 {
		return d
	}
	return 1536
}

func (e *ollamaEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	payload, err := json.Marshal(map[string]any{"model": e.model, "prompt": text})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: ollama embed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedRespBytes))
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: read ollama response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("dbsqlx: ollama status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Embedding []float32 `json:"embedding"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("dbsqlx: decode ollama response: %w", err)
	}
	if len(out.Embedding) == 0 {
		return nil, errors.New("dbsqlx: ollama returned empty embedding")
	}
	e.dims.CompareAndSwap(0, int64(len(out.Embedding)))
	return out.Embedding, nil
}

func (e *ollamaEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec, err := e.Embed(ctx, text)
		if err != nil {
			return nil, err
		}
		out[i] = vec
	}
	return out, nil
}
