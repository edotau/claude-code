// Package dbsqlx provides unified memory database backends (sqlite, memory, chromem, pgvector) and embedders.
package dbsqlx

import (
	"context"
	"errors"
	"fmt"
)

// ErrEmptySessionID is returned when a session-scoped write omits session_id.
var ErrEmptySessionID = errors.New("dbsqlx: session_id is required")

// Opener constructs a Backend for a provider override passed to OpenWith.
type Opener func(ctx context.Context, cfg BackendConfig) (Backend, error)

// SetupHook adapts a function into BackendSetup for post-open init or overriding schema migrations.
type SetupHook struct {
	Override bool
	Fn       func(ctx context.Context, cfg BackendConfig, backend Backend) error
}

// OverridesSchema reports whether Setup replaces the backend's built-in schema initialization.
func (h SetupHook) OverridesSchema() bool { return h.Override }

// Setup executes Fn when non-nil.
func (h SetupHook) Setup(ctx context.Context, cfg BackendConfig, backend Backend) error {
	if h.Fn == nil {
		return nil
	}
	return h.Fn(ctx, cfg, backend)
}

var _ BackendSetup = SetupHook{}

// Open constructs a Backend for cfg.Provider (sqlite default, memory, chromem, or pgvector).
func Open(ctx context.Context, cfg BackendConfig) (Backend, error) {
	return OpenWith(ctx, cfg, nil)
}

// OpenWith constructs a Backend using an explicit provider override when supplied, else the built-in engine.
func OpenWith(ctx context.Context, cfg BackendConfig, overrides map[ProviderKind]Opener) (Backend, error) {
	cfg = cfg.WithDefaults()
	if openFn, ok := overrides[cfg.Provider]; ok && openFn != nil {
		be, err := openFn(ctx, cfg)
		if err != nil {
			return nil, err
		}
		return finalizeBackend(ctx, cfg, be)
	}
	if !cfg.Provider.IsValid() {
		return nil, fmt.Errorf("dbsqlx: unsupported memory provider %q", cfg.Provider)
	}
	switch cfg.Provider {
	case ProviderSQLite:
		return NewSQLite(ctx, cfg)
	case ProviderMemory:
		cfg.Connection = "memory"
		emb, err := NewEmbedder(cfg.Embedding, cfg.Dimensions)
		if err != nil {
			return nil, err
		}
		return NewChromem(cfg, emb)
	case ProviderChromem:
		emb, err := NewEmbedder(cfg.Embedding, cfg.Dimensions)
		if err != nil {
			return nil, err
		}
		return NewChromem(cfg, emb)
	case ProviderPgVector:
		emb, err := NewEmbedder(cfg.Embedding, cfg.Dimensions)
		if err != nil {
			return nil, err
		}
		return NewPgVector(ctx, cfg, emb)
	default:
		return nil, fmt.Errorf("dbsqlx: unsupported memory provider %q", cfg.Provider)
	}
}

// finalizeBackend runs built-in InitSchema unless read-only or overridden, then invokes cfg.Setup if present.
func finalizeBackend[T Backend](ctx context.Context, cfg BackendConfig, b T) (T, error) {
	var zero T
	override := cfg.Setup != nil && cfg.Setup.OverridesSchema()
	if !cfg.ReadOnly && !override {
		if initer, ok := any(b).(SchemaInitializer); ok {
			if err := initer.InitSchema(ctx); err != nil {
				_ = b.Close()
				return zero, err
			}
		}
	}
	if cfg.Setup != nil {
		if err := cfg.Setup.Setup(ctx, cfg, b); err != nil {
			_ = b.Close()
			return zero, err
		}
	}
	return b, nil
}
