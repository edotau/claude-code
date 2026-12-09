package dbsqlx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/philippgille/chromem-go"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
)

// Compile-time contract verification.
var (
	_ memo.Backend           = (*Chromem)(nil)
	_ memo.SchemaInitializer = (*Chromem)(nil)
)

// Chromem implements memo.Backend using embedded chromem-go (in-memory or persistent directory).
type Chromem struct {
	cfg        memo.BackendConfig
	db         *chromem.DB
	emb        memo.Embedder
	personal   *chromem.Collection
	knowledge  *chromem.Collection
	mu         sync.RWMutex
	history    map[string][]memo.ChatMessage
	instanceID string
	seq        atomic.Uint64
}

// NewChromem constructs an embedded vector memory backend backed by chromem-go.
func NewChromem(cfg memo.BackendConfig, emb memo.Embedder) (*Chromem, error) {
	cfg = cfg.WithDefaults()
	if emb == nil {
		var err error
		if emb, err = NewEmbedder(cfg.Embedding, cfg.Dimensions); err != nil {
			return nil, err
		}
	}
	db, err := openChromemDB(cfg.Connection)
	if err != nil {
		return nil, err
	}
	c := &Chromem{
		cfg: cfg, db: db, emb: emb,
		history:    make(map[string][]memo.ChatMessage),
		instanceID: newProviderInstanceID(),
	}
	// Collections must exist even on read-only opens so Recall/SearchKnowledge never dereference nil.
	if err := c.InitSchema(context.Background()); err != nil {
		return nil, err
	}
	return finalizeBackend(context.Background(), cfg, c)
}

// DB returns the underlying *chromem.DB handle for custom setup or migration hooks.
func (c *Chromem) DB() *chromem.DB { return c.db }

// InitSchema ensures the default personal and knowledge vector collections exist.
func (c *Chromem) InitSchema(context.Context) error {
	ef := func(ctx context.Context, text string) ([]float32, error) {
		return c.emb.Embed(ctx, text)
	}
	if c.personal == nil {
		col, err := c.db.GetOrCreateCollection("personal", nil, ef)
		if err != nil {
			return fmt.Errorf("dbsqlx: chromem personal collection: %w", err)
		}
		c.personal = col
	}
	if c.knowledge == nil {
		col, err := c.db.GetOrCreateCollection("knowledge", nil, ef)
		if err != nil {
			return fmt.Errorf("dbsqlx: chromem knowledge collection: %w", err)
		}
		c.knowledge = col
	}
	return nil
}

func openChromemDB(conn string) (*chromem.DB, error) {
	conn = strings.TrimSpace(conn)
	if conn == "" || strings.EqualFold(conn, "memory") {
		return chromem.NewDB(), nil
	}
	db, err := chromem.NewPersistentDB(conn, false)
	if err != nil {
		return nil, fmt.Errorf("dbsqlx: open persistent chromem %q: %w", conn, err)
	}
	return db, nil
}

func newProviderInstanceID() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf("%d-%s", os.Getpid(), hex.EncodeToString(buf[:]))
	}
	return fmt.Sprintf("%d-%x", os.Getpid(), time.Now().UnixNano())
}

// NotesFor returns nil because vector-only backends do not maintain codegraph link tables.
func (*Chromem) NotesFor(context.Context, []graph.NodeID) ([]memo.IndexRow, error) { return nil, nil }

// CheckStale returns nil because vector-only backends do not track codegraph citations.
func (*Chromem) CheckStale(context.Context, graph.Resolver, string) ([]memo.StaleLink, error) {
	return nil, nil
}

// Remember indexes a session-scoped working-memory entry into the personal vector collection.
func (c *Chromem) Remember(ctx context.Context, sessionID string, entry memo.Entry) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ErrEmptySessionID
	}
	id := string(entry.ID)
	if id == "" {
		id = fmt.Sprintf("%s-%s-%d", sid, c.instanceID, c.seq.Add(1))
	}
	title := strings.TrimSpace(entry.Title)
	if title == "" {
		title = id
	}
	path := strings.TrimSpace(entry.Path)
	if path == "" {
		path = "session/" + sid
	}
	meta := map[string]string{
		"session_id": sid,
		"title":      title,
		"path":       path,
		"tags":       strings.Join(entry.Tags, ","),
		"created_at": time.Now().UTC().Format(time.RFC3339),
	}
	content := strings.TrimSpace(title + "\n" + entry.Body)
	return c.personal.AddDocument(ctx, chromem.Document{ID: id, Metadata: meta, Content: content})
}

// ClearSession removes all personal memories and chat history for sessionID.
func (c *Chromem) ClearSession(ctx context.Context, sessionID string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	c.mu.Lock()
	delete(c.history, sid)
	c.mu.Unlock()
	if c.personal.Count() == 0 {
		return nil
	}
	return c.personal.Delete(ctx, map[string]string{"session_id": sid}, nil)
}

// Recall runs semantic similarity search over personal entries, optionally filtered by req.SessionID.
func (c *Chromem) Recall(ctx context.Context, req memo.RecallRequest) (memo.RecallResult, error) {
	count := c.personal.Count()
	if count == 0 {
		return memo.RecallResult{Request: req}, nil
	}
	where := map[string]string(nil)
	if sid := strings.TrimSpace(req.SessionID); sid != "" {
		where = map[string]string{"session_id": sid}
	}
	n := req.Limit
	if n <= 0 {
		n = c.cfg.MaxResults
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		query = "memory"
	}
	results, err := queryChromemBounded(ctx, c.personal, query, n, where)
	if err != nil {
		return memo.RecallResult{Request: req}, err
	}
	hits := make([]memo.RecallHit, 0, len(results))
	for _, r := range results {
		score := float64(r.Similarity)
		hits = append(hits, memo.RecallHit{
			DocID:        memo.DocID(r.ID),
			Path:         r.Metadata["path"],
			Name:         r.Metadata["title"],
			Snippet:      r.Content,
			Score:        score,
			SessionScore: score,
		})
	}
	return applyRecallLimits(req, hits), nil
}

// queryChromemBounded retries with a smaller nResults when a metadata filter matches fewer docs than requested.
func queryChromemBounded(
	ctx context.Context, col *chromem.Collection, query string, limit int, where map[string]string,
) ([]chromem.Result, error) {
	n := min(max(1, limit), col.Count())
	for n >= 1 {
		res, err := col.Query(ctx, query, n, where, nil)
		if err == nil {
			return res, nil
		}
		if !strings.Contains(err.Error(), "nResults must be") {
			return nil, err
		}
		n /= 2
	}
	return nil, nil
}

// IngestDocument chunks (when configured) and indexes one knowledge document into chromem.
func (c *Chromem) IngestDocument(ctx context.Context, doc memo.Document) error {
	if strings.TrimSpace(doc.Content) == "" {
		return errors.New("dbsqlx: document content is required")
	}
	if doc.ID == "" {
		doc.ID = fmt.Sprintf("doc-%s-%d", c.instanceID, c.seq.Add(1))
	}
	parts := []memo.Document{doc}
	if c.cfg.Documents.AutoChunk {
		parts = chunkDocument(doc, c.cfg.ChunkSize, c.cfg.ChunkOverlap)
	}
	for _, p := range parts {
		meta := map[string]string{
			"doc_id":      doc.ID,
			"title":       p.Title,
			"source":      p.Source,
			"type":        string(p.Type),
			"tags":        strings.Join(p.Tags, ","),
			"chunk_index": strconv.Itoa(p.ChunkIndex),
			"created_at":  time.Now().UTC().Format(time.RFC3339),
		}
		if err := c.knowledge.AddDocument(ctx, chromem.Document{ID: p.ID, Metadata: meta, Content: p.Content}); err != nil {
			return err
		}
	}
	return nil
}

// IngestDocuments ingests multiple documents sequentially into the knowledge collection.
func (c *Chromem) IngestDocuments(ctx context.Context, docs []memo.Document) error {
	for _, d := range docs {
		if err := c.IngestDocument(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// SearchKnowledge queries the knowledge collection and applies score, source, type, and tag filters.
func (c *Chromem) SearchKnowledge(ctx context.Context, query string, cfg memo.SearchConfig) ([]memo.KnowledgeHit, error) {
	if c.knowledge.Count() == 0 {
		return nil, nil
	}
	limit := cfg.Limit
	if limit <= 0 {
		limit = c.cfg.KnowledgeMaxResults
	}
	results, err := queryChromemBounded(ctx, c.knowledge, query, limit, nil)
	if err != nil {
		return nil, err
	}
	var out []memo.KnowledgeHit
	for _, r := range results {
		hit := chromemResultToKnowledgeHit(r)
		if !matchKnowledgeFilters(hit, r.Metadata["type"], cfg) {
			continue
		}
		out = append(out, hit)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out, nil
}

func chromemResultToKnowledgeHit(r chromem.Result) memo.KnowledgeHit {
	idx, _ := strconv.Atoi(r.Metadata["chunk_index"])
	created, _ := time.Parse(time.RFC3339, r.Metadata["created_at"])
	var tags []string
	if raw := r.Metadata["tags"]; raw != "" {
		tags = strings.Split(raw, ",")
	}
	docID := r.Metadata["doc_id"]
	if docID == "" {
		docID = r.ID
	}
	return memo.KnowledgeHit{
		DocumentID: docID,
		Title:      r.Metadata["title"],
		Content:    r.Content,
		Source:     r.Metadata["source"],
		Score:      float64(r.Similarity),
		Tags:       tags,
		CreatedAt:  created,
		ChunkIndex: idx,
	}
}

func matchKnowledgeFilters(hit memo.KnowledgeHit, rawType string, cfg memo.SearchConfig) bool {
	if cfg.ScoreThreshold > 0 && hit.Score < cfg.ScoreThreshold {
		return false
	}
	if len(cfg.Sources) > 0 && !slices.Contains(cfg.Sources, hit.Source) {
		return false
	}
	if len(cfg.DocumentTypes) > 0 && !slices.Contains(cfg.DocumentTypes, memo.DocumentType(rawType)) {
		return false
	}
	if len(cfg.Tags) > 0 {
		matched := false
		for _, t := range cfg.Tags {
			if slices.Contains(hit.Tags, t) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// SearchAll runs hybrid search across both personal memory and the knowledge base.
func (c *Chromem) SearchAll(ctx context.Context, query string, cfg memo.SearchConfig) (memo.HybridResult, error) {
	started := time.Now()
	out := memo.HybridResult{Query: query}
	if cfg.IncludePersonal || (!cfg.IncludePersonal && !cfg.IncludeKnowledge) {
		res, err := c.Recall(ctx, memo.RecallRequest{Query: query, SessionID: cfg.SessionID, Limit: cfg.Limit})
		if err != nil {
			return out, err
		}
		out.Personal = res.Hits
	}
	if cfg.IncludeKnowledge || (!cfg.IncludePersonal && !cfg.IncludeKnowledge) {
		hits, err := c.SearchKnowledge(ctx, query, cfg)
		if err != nil {
			return out, err
		}
		out.Knowledge = hits
	}
	out.TotalResults = len(out.Personal) + len(out.Knowledge)
	out.SearchTime = time.Since(started)
	return out, nil
}

// BuildContext assembles a token-budgeted RAGContext from knowledge, personal memory, and chat history.
func (c *Chromem) BuildContext(ctx context.Context, query string, cfg memo.ContextConfig) (memo.RAGContext, error) {
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = c.cfg.RAGMaxContextTokens
	}
	hybrid, err := c.SearchAll(ctx, query, memo.SearchConfig{
		SessionID: cfg.SessionID, Limit: c.cfg.MaxResults, IncludePersonal: true, IncludeKnowledge: true,
	})
	if err != nil {
		return memo.RAGContext{}, err
	}
	var history []memo.ChatMessage
	if cfg.SessionID != "" && cfg.HistoryLimit > 0 {
		history, err = c.GetHistory(ctx, cfg.SessionID, cfg.HistoryLimit)
		if err != nil {
			return memo.RAGContext{}, err
		}
	}
	return assembleRAGContext(query, hybrid.Personal, hybrid.Knowledge, history, cfg), nil
}

// AddMessage appends a chat turn to sessionID's in-memory history.
func (c *Chromem) AddMessage(_ context.Context, sessionID, role, content string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return ErrEmptySessionID
	}
	c.mu.Lock()
	c.history[sid] = append(c.history[sid], memo.ChatMessage{
		Role: role, Content: content, CreatedAt: time.Now().UTC(),
	})
	c.mu.Unlock()
	return nil
}

// GetHistory returns up to limit most recent chat messages for sessionID.
func (c *Chromem) GetHistory(_ context.Context, sessionID string, limit int) ([]memo.ChatMessage, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil
	}
	c.mu.RLock()
	all := c.history[sid]
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	out := slices.Clone(all)
	c.mu.RUnlock()
	return out, nil
}

// Close releases resources held by Chromem.
func (*Chromem) Close() error { return nil }
