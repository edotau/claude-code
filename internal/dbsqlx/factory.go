// Package dbsqlx provides unified memory database backends (sqlite, memory, chromem, pgvector) and embedders.
package dbsqlx

import (
	"context"
	"errors"
	"fmt"

	"github.com/edotau/claude-code/internal/core/memo"
)

// ErrEmptySessionID is returned when a session-scoped write omits session_id.
var ErrEmptySessionID = errors.New("dbsqlx: session_id is required")

// Open constructs a memo.Backend for cfg.Provider (sqlite default, memory, chromem, or pgvector).
func Open(ctx context.Context, cfg memo.BackendConfig) (memo.Backend, error) {
	cfg = cfg.WithDefaults()
	if !cfg.Provider.IsValid() {
		return nil, fmt.Errorf("dbsqlx: unsupported memory provider %q", cfg.Provider)
	}
	switch cfg.Provider {
	case memo.ProviderSQLite:
		return NewSQLite(ctx, cfg)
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
		return nil, fmt.Errorf("dbsqlx: unsupported memory provider %q", cfg.Provider)
	}
}
