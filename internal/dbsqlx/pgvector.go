package dbsqlx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pgvec "github.com/pgvector/pgvector-go"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
)

// Compile-time contract verification.
var (
	_ memo.Backend           = (*PgVector)(nil)
	_ memo.SchemaInitializer = (*PgVector)(nil)
)

// PgVector implements memo.Backend over PostgreSQL with the pgvector extension.
type PgVector struct {
	cfg      memo.BackendConfig
	pool     *pgxpool.Pool
	embedder memo.Embedder
}

// ParsePoolConfig parses a PostgreSQL DSN and applies harness pool defaults.
func ParsePoolConfig(conn string) (*pgxpool.Config, error) {
	conn = strings.TrimSpace(conn)
	if conn == "" {
		return nil, errors.New("dbsqlx: pgvector requires a postgres connection string")
	}
	pc, err := pgxpool.ParseConfig(conn)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: parse pgvector connection: %w", err)
	}
	pc.MaxConns = 25
	pc.MinConns = 2
	pc.MaxConnLifetime = time.Hour
	pc.MaxConnIdleTime = 30 * time.Minute
	pc.HealthCheckPeriod = time.Minute
	return pc, nil
}

// SchemaSQL returns the idempotent DDL statements for pgvector tables and indexes at dims dimensions.
func SchemaSQL(dims int) []string {
	if dims <= 0 {
		dims = 1536
	}
	return []string{
		`CREATE EXTENSION IF NOT EXISTS vector`,
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS personal_memory (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			path TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			embedding vector(%d) NOT NULL,
			tags TEXT[] NOT NULL DEFAULT '{}',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`, dims),
		`CREATE INDEX IF NOT EXISTS idx_personal_memory_session ON personal_memory(session_id)`,
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS knowledge_documents (
			id TEXT PRIMARY KEY,
			doc_id TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT '',
			doc_type TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			embedding vector(%d) NOT NULL,
			metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
			tags TEXT[] NOT NULL DEFAULT '{}',
			chunk_index INT NOT NULL DEFAULT 0,
			chunk_total INT NOT NULL DEFAULT 1,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`, dims),
		`CREATE INDEX IF NOT EXISTS idx_knowledge_documents_source ON knowledge_documents(source)`,
		`CREATE TABLE IF NOT EXISTS chat_history (
			id BIGSERIAL PRIMARY KEY,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_chat_history_session ON chat_history(session_id, id DESC)`,
	}
}

// NewPgVector opens a PostgreSQL pool, ensures pgvector tables exist (when writable), and returns a PgVector backend.
func NewPgVector(ctx context.Context, cfg memo.BackendConfig, emb memo.Embedder) (*PgVector, error) {
	cfg = cfg.WithDefaults()
	if emb == nil {
		var err error
		if emb, err = NewEmbedder(cfg.Embedding, cfg.Dimensions); err != nil {
			return nil, err
		}
	}
	if cfg.Dimensions <= 0 {
		cfg.Dimensions = emb.Dimensions()
	}
	poolCfg, err := ParsePoolConfig(cfg.Connection)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: open pgvector pool: %w", err)
	}
	if err := pingWithRetry(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	p := &PgVector{cfg: cfg, pool: pool, embedder: emb}
	return finalizeBackend(ctx, cfg, p)
}

// Pool returns the underlying *pgxpool.Pool handle for custom setup or migration hooks.
func (p *PgVector) Pool() *pgxpool.Pool { return p.pool }

func pingWithRetry(ctx context.Context, pool *pgxpool.Pool) error {
	backoff := 100 * time.Millisecond
	var lastErr error
	for attempt := range 3 {
		if lastErr = pool.Ping(ctx); lastErr == nil {
			return nil
		}
		if attempt == 2 || ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
	}
	return fmt.Errorf("dbsqlx: ping pgvector: %w", lastErr)
}

// InitSchema applies idempotent pgvector DDL statements when the backend is writable.
func (p *PgVector) InitSchema(ctx context.Context) error {
	if p.cfg.ReadOnly {
		return nil
	}
	for _, stmt := range SchemaSQL(p.cfg.Dimensions) {
		if _, err := p.pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("dbsqlx: pgvector schema: %w", err)
		}
	}
	return nil
}

// Close closes the underlying pgx connection pool.
func (p *PgVector) Close() error {
	if p != nil && p.pool != nil {
		p.pool.Close()
	}
	return nil
}

// NotesFor returns nil because pgvector does not maintain local codegraph link tables.
func (*PgVector) NotesFor(context.Context, []graph.NodeID) ([]memo.IndexRow, error) { return nil, nil }

// CheckStale returns nil because pgvector does not track codegraph citations.
func (*PgVector) CheckStale(context.Context, graph.Resolver, string) ([]memo.StaleLink, error) {
	return nil, nil
}

// Remember embeds and upserts a session-scoped working-memory entry into personal_memory.
func (p *PgVector) Remember(ctx context.Context, sessionID string, entry memo.Entry) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ErrEmptySessionID
	}
	id := string(entry.ID)
	if id == "" {
		id = fmt.Sprintf("%s-%d", sid, time.Now().UTC().UnixNano())
	}
	content := strings.TrimSpace(entry.Title + "\n" + entry.Body)
	vec, err := p.embedder.Embed(ctx, content)
	if err != nil {
		return err
	}
	_, err = p.pool.Exec(ctx, `
		INSERT INTO personal_memory (id, session_id, title, path, content, embedding, tags)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO UPDATE SET title = EXCLUDED.title, content = EXCLUDED.content, embedding = EXCLUDED.embedding
	`, id, sid, entry.Title, entry.Path, content, pgvec.NewVector(vec), entry.Tags)
	return err
}

// ClearSession removes personal memories and chat history for sessionID.
func (p *PgVector) ClearSession(ctx context.Context, sessionID string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	if _, err := p.pool.Exec(ctx, `DELETE FROM personal_memory WHERE session_id = $1`, sid); err != nil {
		return err
	}
	_, err := p.pool.Exec(ctx, `DELETE FROM chat_history WHERE session_id = $1`, sid)
	return err
}

// Recall performs cosine-similarity recall over personal_memory.
func (p *PgVector) Recall(ctx context.Context, req memo.RecallRequest) (memo.RecallResult, error) {
	vec, err := p.embedder.Embed(ctx, req.Query)
	if err != nil {
		return memo.RecallResult{Request: req}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = p.cfg.MaxResults
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, title, path, content, 1 - (embedding <=> $1) AS score
		FROM personal_memory
		WHERE ($2 = '' OR session_id = $2)
		ORDER BY embedding <=> $1
		LIMIT $3
	`, pgvec.NewVector(vec), strings.TrimSpace(req.SessionID), limit)
	if err != nil {
		return memo.RecallResult{Request: req}, fmt.Errorf("dbsqlx: pgvector recall: %w", err)
	}
	defer rows.Close()
	var hits []memo.RecallHit
	for rows.Next() {
		var id, title, path, content string
		var score float64
		if err := rows.Scan(&id, &title, &path, &content, &score); err != nil {
			return memo.RecallResult{Request: req}, err
		}
		hits = append(hits, memo.RecallHit{
			DocID: memo.DocID(id), Name: title, Path: path, Snippet: content, Score: score, SessionScore: score,
		})
	}
	if err := rows.Err(); err != nil {
		return memo.RecallResult{Request: req}, err
	}
	return applyRecallLimits(req, hits), nil
}

// IngestDocument chunks (when configured), embeds, and upserts a knowledge document into knowledge_documents.
func (p *PgVector) IngestDocument(ctx context.Context, doc memo.Document) error {
	if strings.TrimSpace(doc.Content) == "" {
		return errors.New("dbsqlx: document content is required")
	}
	if doc.ID == "" {
		doc.ID = fmt.Sprintf("doc-%d", time.Now().UTC().UnixNano())
	}
	parts := []memo.Document{doc}
	if p.cfg.Documents.AutoChunk {
		parts = chunkDocument(doc, p.cfg.ChunkSize, p.cfg.ChunkOverlap)
	}
	texts := make([]string, len(parts))
	for i, part := range parts {
		texts[i] = part.Content
	}
	vecs, err := p.embedder.EmbedBatch(ctx, texts)
	if err != nil {
		return err
	}
	metaJSON, err := json.Marshal(doc.Metadata)
	if err != nil || len(doc.Metadata) == 0 {
		metaJSON = []byte("{}")
	}
	for i, part := range parts {
		_, err := p.pool.Exec(ctx, `
			INSERT INTO knowledge_documents
				(id, doc_id, title, source, doc_type, content, embedding, metadata, tags, chunk_index, chunk_total)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11)
			ON CONFLICT (id) DO UPDATE SET content = EXCLUDED.content, embedding = EXCLUDED.embedding
		`, part.ID, doc.ID, part.Title, part.Source, string(part.Type), part.Content,
			pgvec.NewVector(vecs[i]), string(metaJSON), part.Tags, part.ChunkIndex, max(1, part.ChunkTotal))
		if err != nil {
			return fmt.Errorf("dbsqlx: pgvector ingest %q: %w", part.ID, err)
		}
	}
	return nil
}

// IngestDocuments ingests multiple documents into knowledge_documents.
func (p *PgVector) IngestDocuments(ctx context.Context, docs []memo.Document) error {
	for _, doc := range docs {
		if err := p.IngestDocument(ctx, doc); err != nil {
			return err
		}
	}
	return nil
}

// SearchKnowledge executes cosine-similarity search against knowledge_documents.
func (p *PgVector) SearchKnowledge(ctx context.Context, query string, cfg memo.SearchConfig) ([]memo.KnowledgeHit, error) {
	vec, err := p.embedder.Embed(ctx, query)
	if err != nil {
		return nil, err
	}
	limit := cfg.Limit
	if limit <= 0 {
		limit = p.cfg.KnowledgeMaxResults
	}
	rows, err := p.pool.Query(ctx, `
		SELECT doc_id, title, source, doc_type, content, tags, chunk_index, created_at, 1 - (embedding <=> $1) AS score
		FROM knowledge_documents
		ORDER BY embedding <=> $1
		LIMIT $2
	`, pgvec.NewVector(vec), limit)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: pgvector search knowledge: %w", err)
	}
	defer rows.Close()
	var out []memo.KnowledgeHit
	for rows.Next() {
		var h memo.KnowledgeHit
		var rawType string
		if err := rows.Scan(&h.DocumentID, &h.Title, &h.Source, &rawType, &h.Content,
			&h.Tags, &h.ChunkIndex, &h.CreatedAt, &h.Score); err != nil {
			return nil, err
		}
		if matchKnowledgeFilters(h, rawType, cfg) {
			out = append(out, h)
		}
	}
	return out, rows.Err()
}

// SearchAll combines personal memory recall and knowledge search over PostgreSQL.
func (p *PgVector) SearchAll(ctx context.Context, query string, cfg memo.SearchConfig) (memo.HybridResult, error) {
	started := time.Now()
	out := memo.HybridResult{Query: query}
	if cfg.IncludePersonal || (!cfg.IncludePersonal && !cfg.IncludeKnowledge) {
		res, err := p.Recall(ctx, memo.RecallRequest{Query: query, SessionID: cfg.SessionID, Limit: cfg.Limit})
		if err != nil {
			return out, err
		}
		out.Personal = res.Hits
	}
	if cfg.IncludeKnowledge || (!cfg.IncludePersonal && !cfg.IncludeKnowledge) {
		hits, err := p.SearchKnowledge(ctx, query, cfg)
		if err != nil {
			return out, err
		}
		out.Knowledge = hits
	}
	out.TotalResults = len(out.Personal) + len(out.Knowledge)
	out.SearchTime = time.Since(started)
	return out, nil
}

// BuildContext assembles a token-budgeted RAGContext from PostgreSQL tables.
func (p *PgVector) BuildContext(ctx context.Context, query string, cfg memo.ContextConfig) (memo.RAGContext, error) {
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = p.cfg.RAGMaxContextTokens
	}
	hybrid, err := p.SearchAll(ctx, query, memo.SearchConfig{
		SessionID: cfg.SessionID, Limit: p.cfg.MaxResults, IncludePersonal: true, IncludeKnowledge: true,
	})
	if err != nil {
		return memo.RAGContext{}, err
	}
	var history []memo.ChatMessage
	if cfg.SessionID != "" && cfg.HistoryLimit > 0 {
		history, err = p.GetHistory(ctx, cfg.SessionID, cfg.HistoryLimit)
		if err != nil {
			return memo.RAGContext{}, err
		}
	}
	return assembleRAGContext(query, hybrid.Personal, hybrid.Knowledge, history, cfg), nil
}

// AddMessage records a chat message row in chat_history.
func (p *PgVector) AddMessage(ctx context.Context, sessionID, role, content string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ErrEmptySessionID
	}
	_, err := p.pool.Exec(ctx,
		`INSERT INTO chat_history (session_id, role, content) VALUES ($1, $2, $3)`, sid, role, content)
	return err
}

// GetHistory returns up to limit recent chat messages for sessionID in chronological order.
func (p *PgVector) GetHistory(ctx context.Context, sessionID string, limit int) ([]memo.ChatMessage, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := p.pool.Query(ctx, `
		SELECT role, content, created_at FROM (
			SELECT id, role, content, created_at FROM chat_history WHERE session_id = $1 ORDER BY id DESC LIMIT $2
		) sub ORDER BY id ASC
	`, sid, limit)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: pgvector history: %w", err)
	}
	defer rows.Close()
	var out []memo.ChatMessage
	for rows.Next() {
		var m memo.ChatMessage
		if err := rows.Scan(&m.Role, &m.Content, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
