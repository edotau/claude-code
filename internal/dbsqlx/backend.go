package dbsqlx

import (
	"context"
	"io"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
)

// ProviderKind selects the backing storage engine for the memory factory.
type ProviderKind string

const (
	ProviderSQLite   ProviderKind = "sqlite"
	ProviderMemory   ProviderKind = "memory"
	ProviderChromem  ProviderKind = "chromem"
	ProviderPgVector ProviderKind = "pgvector"
)

// IsValid reports whether k names a supported memory backend provider.
func (k ProviderKind) IsValid() bool {
	switch k {
	case ProviderSQLite, ProviderMemory, ProviderChromem, ProviderPgVector:
		return true
	}
	return false
}

// DocumentType classifies an ingested knowledge document.
type DocumentType string

const (
	DocPDF      DocumentType = "pdf"
	DocText     DocumentType = "txt"
	DocMarkdown DocumentType = "md"
	DocWeb      DocumentType = "web"
	DocCode     DocumentType = "code"
	DocJSON     DocumentType = "json"
)

// IsValid reports whether t is a known document type.
func (t DocumentType) IsValid() bool {
	switch t {
	case DocPDF, DocText, DocMarkdown, DocWeb, DocCode, DocJSON:
		return true
	}
	return false
}

// Document is a knowledge base document or chunk ingested into a vector/RAG backend.
type Document struct {
	ID         string         `json:"id"`
	Title      string         `json:"title,omitempty"`
	Content    string         `json:"content"`
	Source     string         `json:"source,omitempty"`
	Type       DocumentType   `json:"type,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Tags       []string       `json:"tags,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	ChunkIndex int            `json:"chunk_index,omitempty"`
	ChunkTotal int            `json:"chunk_total,omitempty"`
}

// ChatMessage is one session-scoped conversational message stored by a memory backend.
type ChatMessage struct {
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

// KnowledgeHit is one ranked result returned from knowledge-base search.
type KnowledgeHit struct {
	DocumentID string         `json:"document_id"`
	Title      string         `json:"title,omitempty"`
	Content    string         `json:"content"`
	Source     string         `json:"source,omitempty"`
	Score      float64        `json:"score"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Tags       []string       `json:"tags,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	ChunkIndex int            `json:"chunk_index,omitempty"`
}

// HybridResult combines personal working-memory hits with knowledge-base search hits.
type HybridResult struct {
	Personal     []memo.RecallHit `json:"personal,omitempty"`
	Knowledge    []KnowledgeHit   `json:"knowledge,omitempty"`
	Query        string           `json:"query"`
	TotalResults int              `json:"total_results"`
	SearchTime   time.Duration    `json:"search_time"`
}

// RAGContext holds formatted context assembled from personal memory, knowledge, and chat history.
type RAGContext struct {
	Query       string           `json:"query"`
	Personal    []memo.RecallHit `json:"personal,omitempty"`
	Knowledge   []KnowledgeHit   `json:"knowledge,omitempty"`
	ChatHistory []ChatMessage    `json:"chat_history,omitempty"`
	ContextText string           `json:"context_text"`
	Sources     []string         `json:"sources,omitempty"`
	TokenCount  int              `json:"token_count"`
	Timestamp   time.Time        `json:"timestamp"`
}

// DateRange bounds search results by creation timestamp.
type DateRange struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// SearchConfig configures knowledge and hybrid search filters and weighting.
type SearchConfig struct {
	SessionID        string         `json:"session_id,omitempty"`
	Limit            int            `json:"limit,omitempty"`
	ScoreThreshold   float64        `json:"score_threshold,omitempty"`
	Sources          []string       `json:"sources,omitempty"`
	DocumentTypes    []DocumentType `json:"document_types,omitempty"`
	Tags             []string       `json:"tags,omitempty"`
	DateRange        *DateRange     `json:"date_range,omitempty"`
	HybridWeight     float64        `json:"hybrid_weight,omitempty"`
	IncludePersonal  bool           `json:"include_personal,omitempty"`
	IncludeKnowledge bool           `json:"include_knowledge,omitempty"`
}

// ContextConfig configures RAG context assembly budgets and weights.
type ContextConfig struct {
	SessionID       string  `json:"session_id,omitempty"`
	MaxTokens       int     `json:"max_tokens,omitempty"`
	PersonalWeight  float64 `json:"personal_weight,omitempty"`
	KnowledgeWeight float64 `json:"knowledge_weight,omitempty"`
	HistoryLimit    int     `json:"history_limit,omitempty"`
	IncludeSources  bool    `json:"include_sources,omitempty"`
}

// DocumentConfig controls document chunking and ingestion defaults.
type DocumentConfig struct {
	AutoChunk      bool     `json:"auto_chunk,omitempty" toml:"auto_chunk"`
	SupportedTypes []string `json:"supported_types,omitempty" toml:"supported_types"`
	MaxFileBytes   int64    `json:"max_file_bytes,omitempty" toml:"max_file_bytes"`
}

// EmbeddingConfig configures vector embedding generation; APIKey is omitted from JSON serialization.
type EmbeddingConfig struct {
	Provider       string `json:"provider,omitempty" toml:"provider"`
	Model          string `json:"model,omitempty" toml:"model"`
	BaseURL        string `json:"base_url,omitempty" toml:"base_url"`
	APIKey         string `json:"-" toml:"-"`
	MaxBatchSize   int    `json:"max_batch_size,omitempty" toml:"max_batch_size"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" toml:"timeout_seconds"`
}

// HybridSearchConfig tunes lexical vs semantic weighting for hybrid vector search.
type HybridSearchConfig struct {
	HybridSearch   bool    `json:"hybrid_search,omitempty" toml:"hybrid_search"`
	KeywordWeight  float64 `json:"keyword_weight,omitempty" toml:"keyword_weight"`
	SemanticWeight float64 `json:"semantic_weight,omitempty" toml:"semantic_weight"`
}

// BackendConfig configures a memory backend (sqlite, memory, chromem, pgvector); Connection stays out of JSON.
type BackendConfig struct {
	Provider                ProviderKind       `json:"provider,omitempty" toml:"provider"`
	Connection              string             `json:"-" toml:"connection"`
	MemoryDir               string             `json:"memory_dir,omitempty" toml:"memory_dir"`
	SessionDir              string             `json:"session_dir,omitempty" toml:"session_dir"`
	ReadOnly                bool               `json:"read_only,omitempty" toml:"read_only"`
	MaxResults              int                `json:"max_results,omitempty" toml:"max_results"`
	Dimensions              int                `json:"dimensions,omitempty" toml:"dimensions"`
	KnowledgeMaxResults     int                `json:"knowledge_max_results,omitempty" toml:"knowledge_max_results"`
	KnowledgeScoreThreshold float64            `json:"knowledge_score_threshold,omitempty" toml:"knowledge_score_threshold"`
	ChunkSize               int                `json:"chunk_size,omitempty" toml:"chunk_size"`
	ChunkOverlap            int                `json:"chunk_overlap,omitempty" toml:"chunk_overlap"`
	RAGMaxContextTokens     int                `json:"rag_max_context_tokens,omitempty" toml:"rag_max_context_tokens"`
	RAGPersonalWeight       float64            `json:"rag_personal_weight,omitempty" toml:"rag_personal_weight"`
	RAGKnowledgeWeight      float64            `json:"rag_knowledge_weight,omitempty" toml:"rag_knowledge_weight"`
	RAGIncludeSources       bool               `json:"rag_include_sources,omitempty" toml:"rag_include_sources"`
	Documents               DocumentConfig     `json:"documents,omitzero" toml:"documents"`
	Embedding               EmbeddingConfig    `json:"embedding,omitzero" toml:"embedding"`
	Search                  HybridSearchConfig `json:"search,omitzero" toml:"search"`
	Setup                   BackendSetup       `json:"-" toml:"-"`
}

// WithDefaults returns a copy of c populated with sane defaults for unset fields.
func (c BackendConfig) WithDefaults() BackendConfig {
	if c.Provider == "" {
		c.Provider = ProviderSQLite
	}
	if c.MaxResults <= 0 {
		c.MaxResults = 10
	}
	if c.Dimensions <= 0 {
		c.Dimensions = 1536
	}
	if c.Connection == "" && c.Provider == ProviderMemory {
		c.Connection = "memory"
	}
	c.applyRAGDefaults()
	c.applyEmbedDefaults()
	return c
}

func (c *BackendConfig) applyRAGDefaults() {
	if c.KnowledgeMaxResults <= 0 {
		c.KnowledgeMaxResults = 20
	}
	if c.ChunkSize <= 0 {
		c.ChunkSize = 1000
	}
	if c.ChunkOverlap <= 0 {
		c.ChunkOverlap = 200
	}
	if c.RAGMaxContextTokens <= 0 {
		c.RAGMaxContextTokens = 4000
	}
	if c.RAGPersonalWeight <= 0 {
		c.RAGPersonalWeight = 0.3
	}
	if c.RAGKnowledgeWeight <= 0 {
		c.RAGKnowledgeWeight = 0.7
	}
	if len(c.Documents.SupportedTypes) == 0 {
		c.Documents.SupportedTypes = []string{"pdf", "txt", "md", "web", "code", "json"}
	}
	if c.Documents.MaxFileBytes <= 0 {
		c.Documents.MaxFileBytes = 10 << 20
	}
}

func (c *BackendConfig) applyEmbedDefaults() {
	if c.Embedding.Provider == "" {
		c.Embedding.Provider = "dummy"
	}
	if c.Embedding.Model == "" {
		c.Embedding.Model = "text-embedding-3-small"
	}
	if c.Embedding.MaxBatchSize <= 0 {
		c.Embedding.MaxBatchSize = 100
	}
	if c.Embedding.TimeoutSeconds <= 0 {
		c.Embedding.TimeoutSeconds = 30
	}
	if c.Search.KeywordWeight <= 0 {
		c.Search.KeywordWeight = 0.3
	}
	if c.Search.SemanticWeight <= 0 {
		c.Search.SemanticWeight = 0.7
	}
}

// Embedder turns text into fixed-dimension dense vectors for semantic memory backends.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
	Dimensions() int
}

// KnowledgeStore ingests documents and performs knowledge, hybrid, and RAG context queries.
type KnowledgeStore interface {
	IngestDocument(ctx context.Context, doc Document) error
	IngestDocuments(ctx context.Context, docs []Document) error
	SearchKnowledge(ctx context.Context, query string, cfg SearchConfig) ([]KnowledgeHit, error)
	SearchAll(ctx context.Context, query string, cfg SearchConfig) (HybridResult, error)
	BuildContext(ctx context.Context, query string, cfg ContextConfig) (RAGContext, error)
}

// ChatStore records and retrieves per-session conversational history.
type ChatStore interface {
	AddMessage(ctx context.Context, sessionID, role, content string) error
	GetHistory(ctx context.Context, sessionID string, limit int) ([]ChatMessage, error)
}

// SchemaInitializer is an optional Backend capability for engines exposing explicit schema setup or reconciliation.
type SchemaInitializer interface {
	InitSchema(ctx context.Context) error
}

// BackendSetup overrides built-in schema migration or runs custom post-open initialization for a Backend.
type BackendSetup interface {
	OverridesSchema() bool
	Setup(ctx context.Context, cfg BackendConfig, backend Backend) error
}

// Backend is the unified contract implemented by optional memory providers (sqlite, memory, chromem, pgvector).
type Backend interface {
	memo.WorkingStore
	KnowledgeStore
	ChatStore
	io.Closer
}

func ingestAll(ctx context.Context, b Backend, docs []Document) error {
	for _, doc := range docs {
		if err := b.IngestDocument(ctx, doc); err != nil {
			return err
		}
	}
	return nil
}

// searchAll queries personal memory, the knowledge base, or both when cfg names neither.
func searchAll(ctx context.Context, b Backend, query string, cfg SearchConfig) (HybridResult, error) {
	started := time.Now()
	out := HybridResult{Query: query}
	both := !cfg.IncludePersonal && !cfg.IncludeKnowledge
	if cfg.IncludePersonal || both {
		res, err := b.Recall(ctx, memo.RecallRequest{Query: query, SessionID: cfg.SessionID, Limit: cfg.Limit})
		if err != nil {
			return out, err
		}
		out.Personal = res.Hits
	}
	if cfg.IncludeKnowledge || both {
		hits, err := b.SearchKnowledge(ctx, query, cfg)
		if err != nil {
			return out, err
		}
		out.Knowledge = hits
	}
	out.TotalResults = len(out.Personal) + len(out.Knowledge)
	out.SearchTime = time.Since(started)
	return out, nil
}

// buildContext assembles a token-budgeted RAGContext from b's memory, knowledge and chat history.
func buildContext(ctx context.Context, b Backend, base BackendConfig, query string, cfg ContextConfig) (RAGContext, error) {
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = base.RAGMaxContextTokens
	}
	hybrid, err := b.SearchAll(ctx, query, SearchConfig{
		SessionID: cfg.SessionID, Limit: base.MaxResults, IncludePersonal: true, IncludeKnowledge: true,
	})
	if err != nil {
		return RAGContext{}, err
	}
	var history []ChatMessage
	if cfg.SessionID != "" && cfg.HistoryLimit > 0 {
		history, err = b.GetHistory(ctx, cfg.SessionID, cfg.HistoryLimit)
		if err != nil {
			return RAGContext{}, err
		}
	}
	return assembleRAGContext(query, hybrid.Personal, hybrid.Knowledge, history, cfg), nil
}
