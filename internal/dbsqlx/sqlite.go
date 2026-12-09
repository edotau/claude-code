package dbsqlx

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

const sqliteSchema = `CREATE TABLE IF NOT EXISTS memories (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL,
	path TEXT NOT NULL DEFAULT '',
	tags TEXT NOT NULL DEFAULT '[]',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_memories_session ON memories(session_id, created_at);
CREATE TABLE IF NOT EXISTS knowledge_docs (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT '',
	doc_type TEXT NOT NULL DEFAULT '',
	tags TEXT NOT NULL DEFAULT '[]',
	chunk_index INTEGER NOT NULL DEFAULT 0,
	chunk_total INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS chat_history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chat_history_session ON chat_history(session_id, id);`

// SQLiteBackend implements memo.Backend, memo.SessionForker, and memo.SchemaInitializer over internal/store/sqlite.
type SQLiteBackend struct {
	db     *sql.DB
	cfg    memo.BackendConfig
	dbPath string
	seq    atomic.Uint64
}

var (
	_ memo.Backend           = (*SQLiteBackend)(nil)
	_ memo.SessionForker     = (*SQLiteBackend)(nil)
	_ memo.SchemaInitializer = (*SQLiteBackend)(nil)
)

// NewSQLite opens a SQLite memo.Backend (":memory:" or "memory" opens an in-memory SQLite DB).
func NewSQLite(ctx context.Context, cfg memo.BackendConfig) (*SQLiteBackend, error) {
	cfg = cfg.WithDefaults()
	conn := strings.TrimSpace(cfg.Connection)
	var (
		db     *sql.DB
		err    error
		dbPath string
	)
	switch {
	case conn == "" || conn == ":memory:" || conn == "memory":
		db, err = sqlite.OpenMemory()
	case cfg.ReadOnly:
		db, err = sqlite.OpenReadOnlyContext(ctx, conn)
	default:
		dbPath = conn
		db, err = sqlite.Open(conn)
	}
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: open sqlite: %w", err)
	}
	return finalizeBackend(ctx, cfg, &SQLiteBackend{db: db, cfg: cfg, dbPath: dbPath})
}

// DB returns the underlying *sql.DB handle for custom setup or migration hooks.
func (s *SQLiteBackend) DB() *sql.DB { return s.db }

// Schema returns the single declarative SQLite schema descriptor for this backend.
func (s *SQLiteBackend) Schema() sqlite.Schema {
	return sqlite.Schema{Name: "dbsqlx", DDL: sqliteSchema, DBPath: s.dbPath}
}

// InitSchema reconciles the SQLite database against the canonical dbsqlx schema when writable.
func (s *SQLiteBackend) InitSchema(ctx context.Context) error {
	if s.cfg.ReadOnly {
		return nil
	}
	if err := sqlite.Reconcile(ctx, s.db, s.Schema()); err != nil {
		return fmt.Errorf("dbsqlx: reconcile sqlite: %w", err)
	}
	return nil
}

// NotesFor returns nil because standalone SQLite memory records do not maintain codegraph link tables.
func (*SQLiteBackend) NotesFor(context.Context, []graph.NodeID) ([]memo.IndexRow, error) {
	return nil, nil
}

// CheckStale returns nil because standalone SQLite memory records do not track codegraph citations.
func (*SQLiteBackend) CheckStale(context.Context, graph.Resolver, string) ([]memo.StaleLink, error) {
	return nil, nil
}

// Remember persists one session-scoped memory entry in SQLite.
func (s *SQLiteBackend) Remember(ctx context.Context, sessionID string, entry memo.Entry) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ErrEmptySessionID
	}
	body := strings.TrimSpace(entry.Body)
	if body == "" {
		return nil
	}
	id := string(entry.ID)
	if id == "" {
		id = fmt.Sprintf("%s-%d-%d", sid, time.Now().UnixNano(), s.seq.Add(1))
	}
	tagsRaw, _ := json.Marshal(entry.Tags)
	ts := entry.CreatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO memories (id, session_id, title, body, path, tags, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, sid, entry.Title, body, entry.Path, string(tagsRaw), ts.Format(time.RFC3339Nano),
	)
	return err
}

// Recall retrieves matching session memories ranked by lexical token overlap and recency.
func (s *SQLiteBackend) Recall(ctx context.Context, req memo.RecallRequest) (memo.RecallResult, error) {
	q := `SELECT id, session_id, title, body, path FROM memories`
	var args []any
	if sid := strings.TrimSpace(req.SessionID); sid != "" {
		q += ` WHERE session_id = ?`
		args = append(args, sid)
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return memo.RecallResult{Request: req}, fmt.Errorf("dbsqlx: sqlite recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tokens := textx.Tokenize(req.Query)
	var hits []memo.RecallHit
	for rows.Next() {
		var id, sid, title, body, path string
		if err := rows.Scan(&id, &sid, &title, &body, &path); err != nil {
			continue
		}
		score := lexicalMatchScore(tokens, title+" "+body+" "+path)
		if len(tokens) > 0 && score <= 0 {
			continue
		}
		if path == "" {
			path = "session:" + sid
		}
		hits = append(hits, memo.RecallHit{
			DocID: memo.DocID(id), Path: path, Name: title, Snippet: body, Score: score, LexScore: score,
		})
	}
	if err := rows.Err(); err != nil {
		return memo.RecallResult{Request: req}, fmt.Errorf("dbsqlx: sqlite recall rows: %w", err)
	}
	slices.SortStableFunc(hits, func(a, b memo.RecallHit) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return 0
	})
	return applyRecallLimits(req, hits), nil
}

// ClearSession deletes all memories and chat turns for sessionID.
func (s *SQLiteBackend) ClearSession(ctx context.Context, sessionID string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE session_id = ?`, sid); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM chat_history WHERE session_id = ?`, sid)
		return err
	})
}

// ForkSession copies parent's memories into child under fresh IDs.
func (s *SQLiteBackend) ForkSession(parentID, childID string) error {
	p, c := strings.TrimSpace(parentID), strings.TrimSpace(childID)
	if p == "" || c == "" || p == c {
		return nil
	}
	return sqlite.WithTx(context.Background(), s.db, func(tx *sql.Tx) error {
		return s.copySessionRows(context.Background(), tx, p, c)
	})
}

// CommitSession copies child's memories into parent and removes child's session rows.
func (s *SQLiteBackend) CommitSession(ctx context.Context, childID, parentID string) error {
	c, p := strings.TrimSpace(childID), strings.TrimSpace(parentID)
	if c == "" || p == "" || c == p {
		return nil
	}
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := s.copySessionRows(ctx, tx, c, p); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM memories WHERE session_id = ?`, c)
		return err
	})
}

func (s *SQLiteBackend) copySessionRows(ctx context.Context, tx *sql.Tx, src, dst string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT title, body, path, tags, created_at FROM memories WHERE session_id = ? ORDER BY created_at`, src)
	if err != nil {
		return err
	}
	type row struct{ title, body, path, tags, created string }
	var copied []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.title, &r.body, &r.path, &r.tags, &r.created); err != nil {
			_ = rows.Close()
			return err
		}
		copied = append(copied, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range copied {
		id := fmt.Sprintf("%s-%d-%d", dst, time.Now().UnixNano(), s.seq.Add(1))
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memories (id, session_id, title, body, path, tags, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, dst, r.title, r.body, r.path, r.tags, r.created,
		); err != nil {
			return err
		}
	}
	return nil
}

// IngestDocument chunks (when AutoChunk is enabled) and stores a knowledge document in SQLite.
func (s *SQLiteBackend) IngestDocument(ctx context.Context, doc memo.Document) error {
	if strings.TrimSpace(doc.Content) == "" {
		return errors.New("dbsqlx: document content is required")
	}
	parts := []memo.Document{doc}
	if s.cfg.Documents.AutoChunk {
		parts = chunkDocument(doc, s.cfg.ChunkSize, s.cfg.ChunkOverlap)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		for i, part := range parts {
			id := part.ID
			if id == "" {
				id = fmt.Sprintf("doc-%d-%d-%d", time.Now().UnixNano(), s.seq.Add(1), i)
			}
			tagsRaw, _ := json.Marshal(part.Tags)
			if _, err := tx.ExecContext(ctx,
				`INSERT OR REPLACE INTO knowledge_docs
				 (id, title, content, source, doc_type, tags, chunk_index, chunk_total, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, part.Title, part.Content, part.Source, string(part.Type), string(tagsRaw),
				part.ChunkIndex, max(1, part.ChunkTotal), now,
			); err != nil {
				return fmt.Errorf("dbsqlx: sqlite ingest %q: %w", id, err)
			}
		}
		return nil
	})
}

// IngestDocuments ingests multiple knowledge documents into SQLite.
func (s *SQLiteBackend) IngestDocuments(ctx context.Context, docs []memo.Document) error {
	for _, doc := range docs {
		if err := s.IngestDocument(ctx, doc); err != nil {
			return err
		}
	}
	return nil
}

// SearchKnowledge searches ingested SQLite knowledge documents by token overlap and filters.
func (s *SQLiteBackend) SearchKnowledge(ctx context.Context, query string, cfg memo.SearchConfig) ([]memo.KnowledgeHit, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, content, source, doc_type, tags, chunk_index, created_at FROM knowledge_docs ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: sqlite search knowledge: %w", err)
	}
	defer func() { _ = rows.Close() }()
	hits, err := scanSQLiteKnowledge(rows, textx.Tokenize(query), cfg)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(hits, func(a, b memo.KnowledgeHit) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return 0
	})
	limit := cfg.Limit
	if limit <= 0 {
		limit = s.cfg.MaxResults
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func scanSQLiteKnowledge(rows *sql.Rows, tokens []string, cfg memo.SearchConfig) ([]memo.KnowledgeHit, error) {
	var hits []memo.KnowledgeHit
	for rows.Next() {
		var id, title, content, source, docType, tagsJSON, createdStr string
		var chunkIdx int
		if err := rows.Scan(&id, &title, &content, &source, &docType, &tagsJSON, &chunkIdx, &createdStr); err != nil {
			continue
		}
		score := lexicalMatchScore(tokens, title+" "+content+" "+source)
		if len(tokens) > 0 && score <= 0 {
			continue
		}
		var tags []string
		_ = json.Unmarshal([]byte(tagsJSON), &tags)
		created, _ := time.Parse(time.RFC3339Nano, createdStr)
		hit := memo.KnowledgeHit{
			DocumentID: id, Title: title, Content: content, Source: source,
			Score: score, Tags: tags, CreatedAt: created, ChunkIndex: chunkIdx,
		}
		if !matchKnowledgeFilters(hit, docType, cfg) {
			continue
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dbsqlx: sqlite search rows: %w", err)
	}
	return hits, nil
}

// SearchAll combines session memory recall with SQLite knowledge search.
func (s *SQLiteBackend) SearchAll(ctx context.Context, query string, cfg memo.SearchConfig) (memo.HybridResult, error) {
	started := time.Now()
	out := memo.HybridResult{Query: query}
	if cfg.IncludePersonal || (!cfg.IncludePersonal && !cfg.IncludeKnowledge) {
		res, err := s.Recall(ctx, memo.RecallRequest{Query: query, SessionID: cfg.SessionID, Limit: cfg.Limit})
		if err != nil {
			return out, err
		}
		out.Personal = res.Hits
	}
	if cfg.IncludeKnowledge || (!cfg.IncludePersonal && !cfg.IncludeKnowledge) {
		hits, err := s.SearchKnowledge(ctx, query, cfg)
		if err != nil {
			return out, err
		}
		out.Knowledge = hits
	}
	out.TotalResults = len(out.Personal) + len(out.Knowledge)
	out.SearchTime = time.Since(started)
	return out, nil
}

// BuildContext assembles a token-budgeted RAGContext from SQLite recall, knowledge, and chat history.
func (s *SQLiteBackend) BuildContext(ctx context.Context, query string, cfg memo.ContextConfig) (memo.RAGContext, error) {
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = s.cfg.RAGMaxContextTokens
	}
	hybrid, err := s.SearchAll(ctx, query, memo.SearchConfig{
		SessionID: cfg.SessionID, Limit: s.cfg.MaxResults, IncludePersonal: true, IncludeKnowledge: true,
	})
	if err != nil {
		return memo.RAGContext{}, err
	}
	var history []memo.ChatMessage
	if cfg.SessionID != "" && cfg.HistoryLimit > 0 {
		history, err = s.GetHistory(ctx, cfg.SessionID, cfg.HistoryLimit)
		if err != nil {
			return memo.RAGContext{}, err
		}
	}
	return assembleRAGContext(query, hybrid.Personal, hybrid.Knowledge, history, cfg), nil
}

// AddMessage appends a persistent chat message for sessionID in SQLite.
func (s *SQLiteBackend) AddMessage(ctx context.Context, sessionID, role, content string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ErrEmptySessionID
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_history (session_id, role, content, created_at) VALUES (?, ?, ?, ?)`,
		sid, role, content, time.Now().UTC().Format(time.RFC3339Nano),
	)
	return err
}

// GetHistory returns up to limit most recent chat messages for sessionID in chronological order.
func (s *SQLiteBackend) GetHistory(ctx context.Context, sessionID string, limit int) ([]memo.ChatMessage, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT role, content, created_at FROM chat_history WHERE session_id = ? ORDER BY id DESC LIMIT ?`,
		sid, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: sqlite history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []memo.ChatMessage
	for rows.Next() {
		var m memo.ChatMessage
		var ts string
		if err := rows.Scan(&m.Role, &m.Content, &ts); err != nil {
			continue
		}
		m.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, m)
	}
	slices.Reverse(out)
	return out, rows.Err()
}

// Close closes the underlying SQLite database handle.
func (s *SQLiteBackend) Close() error { return s.db.Close() }

func lexicalMatchScore(tokens []string, hay string) float64 {
	if len(tokens) == 0 {
		return 1.0
	}
	low := strings.ToLower(hay)
	matched := 0
	for _, tok := range tokens {
		if strings.Contains(low, tok) {
			matched++
		}
	}
	return float64(matched) / float64(len(tokens))
}
