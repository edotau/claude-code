package providers

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
)

// Open constructs a memo.Backend for cfg.Provider (sqlite default, memory, chromem, or pgvector).
func Open(ctx context.Context, cfg memo.BackendConfig) (memo.Backend, error) {
	cfg = cfg.WithDefaults()
	if !cfg.Provider.IsValid() {
		return nil, fmt.Errorf("providers: unsupported memory provider %q", cfg.Provider)
	}
	switch cfg.Provider {
	case memo.ProviderSQLite:
		return openSQLiteBackend(ctx, cfg)
	case memo.ProviderMemory:
		cfg.Connection = "memory"
		emb, err := NewEmbedder(cfg.Embedding, cfg.Dimensions)
		if err != nil {
			return nil, err
		}
		return NewChromem(cfg, emb)
	case memo.ProviderChromem:
		emb, err := NewEmbedder(cfg.Embedding, cfg.Dimensions)
		if err != nil {
			return nil, err
		}
		return NewChromem(cfg, emb)
	case memo.ProviderPgVector:
		emb, err := NewEmbedder(cfg.Embedding, cfg.Dimensions)
		if err != nil {
			return nil, err
		}
		return NewPgVector(ctx, cfg, emb)
	default:
		return nil, fmt.Errorf("providers: unsupported memory provider %q", cfg.Provider)
	}
}

// sqliteBackend wraps bank.WorkingMemory (plus optional SQLite base store) as a memo.Backend.
type sqliteBackend struct {
	*bank.WorkingMemory
	cfg     memo.BackendConfig
	closeDB func() error
	mu      sync.RWMutex
	history map[string][]memo.ChatMessage
}

var (
	_ memo.Backend       = (*sqliteBackend)(nil)
	_ memo.SessionForker = (*sqliteBackend)(nil)
)

func openSQLiteBackend(ctx context.Context, cfg memo.BackendConfig) (*sqliteBackend, error) {
	memDir, dbPath := bank.DefaultPaths()
	if strings.TrimSpace(cfg.MemoryDir) != "" {
		memDir = cfg.MemoryDir
	}
	if strings.TrimSpace(cfg.Connection) != "" {
		dbPath = cfg.Connection
	}
	var base memo.Store
	closeDB := func() error { return nil }
	if dbPath != "" {
		var (
			store *bank.Store
			err   error
		)
		if cfg.ReadOnly {
			store, err = bank.OpenReadOnlyContext(ctx, memDir, dbPath)
		} else {
			store, err = bank.Open(ctx, memDir, dbPath)
		}
		if err == nil {
			base = store
			closeDB = store.Close
		} else if !cfg.ReadOnly {
			return nil, err
		}
	}
	return &sqliteBackend{
		WorkingMemory: bank.NewWorkingMemory(base, cfg.SessionDir),
		cfg:           cfg,
		closeDB:       closeDB,
		history:       make(map[string][]memo.ChatMessage),
	}, nil
}

// IngestDocument records a knowledge document as a working-memory entry under session "knowledge".
func (s *sqliteBackend) IngestDocument(ctx context.Context, doc memo.Document) error {
	return s.Remember(ctx, "knowledge", memo.Entry{
		ID:    memo.EntryID(doc.ID),
		Title: doc.Title,
		Body:  doc.Content,
		Path:  doc.Source,
		Tags:  doc.Tags,
	})
}

// IngestDocuments ingests multiple documents into the SQLite working-memory knowledge session.
func (s *sqliteBackend) IngestDocuments(ctx context.Context, docs []memo.Document) error {
	for _, doc := range docs {
		if err := s.IngestDocument(ctx, doc); err != nil {
			return err
		}
	}
	return nil
}

// SearchKnowledge queries the persistent SQLite bank plus ingested knowledge entries.
func (s *sqliteBackend) SearchKnowledge(ctx context.Context, query string, cfg memo.SearchConfig) ([]memo.KnowledgeHit, error) {
	res, err := s.Recall(ctx, memo.RecallRequest{
		Query: query, SessionID: "knowledge", Limit: cfg.Limit,
	})
	if err != nil {
		return nil, err
	}
	hits := make([]memo.KnowledgeHit, 0, len(res.Hits))
	for _, h := range res.Hits {
		hits = append(hits, memo.KnowledgeHit{
			DocumentID: string(h.DocID), Title: h.Name, Content: h.Snippet, Source: h.Path, Score: h.Score,
		})
	}
	return hits, nil
}

// SearchAll combines session recall with SQLite knowledge recall.
func (s *sqliteBackend) SearchAll(ctx context.Context, query string, cfg memo.SearchConfig) (memo.HybridResult, error) {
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

// BuildContext assembles a token-budgeted RAGContext from SQLite recall and chat history.
func (s *sqliteBackend) BuildContext(ctx context.Context, query string, cfg memo.ContextConfig) (memo.RAGContext, error) {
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

// AddMessage appends a chat turn for sessionID in memory.
func (s *sqliteBackend) AddMessage(_ context.Context, sessionID, role, content string) error {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return bank.ErrEmptySessionID
	}
	s.mu.Lock()
	s.history[sid] = append(s.history[sid], memo.ChatMessage{
		Role: role, Content: content, CreatedAt: time.Now().UTC(),
	})
	s.mu.Unlock()
	return nil
}

// GetHistory returns up to limit most recent chat messages for sessionID.
func (s *sqliteBackend) GetHistory(_ context.Context, sessionID string, limit int) ([]memo.ChatMessage, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil
	}
	s.mu.RLock()
	all := s.history[sid]
	if limit > 0 && len(all) > limit {
		all = all[len(all)-limit:]
	}
	out := slices.Clone(all)
	s.mu.RUnlock()
	return out, nil
}

// Close closes the underlying SQLite bank handle if opened.
func (s *sqliteBackend) Close() error { return s.closeDB() }
