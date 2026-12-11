package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
)

// overlaySnapshot holds the immutable read-only tables decoded from one vault state so a single launch or plan does
// not reopen vault-v1.db and re-decode shipped JSON defaults repeatedly.
type overlaySnapshot struct {
	reg     *registry.Registry
	cat     *models.Catalog
	tbl     *table.Table
	records AgentRecords
	env     map[string]string
}

var overlayCache struct {
	mu    sync.Mutex
	path  string
	stamp [2]fileStamp
	snap  *overlaySnapshot
}

// loadOverlaySnapshot opens vaultPath read-only at most once per (path, db+wal file stamp) and decodes the provider
// registry, model catalog, routing table, agent records, and non-secret env bucket together.
func loadOverlaySnapshot(ctx context.Context, vaultPath string) (*overlaySnapshot, error) {
	dbPath := DefaultVaultPath(vaultPath)
	stamp := [2]fileStamp{statFileStamp(dbPath), walFileStamp(dbPath + "-wal")}
	overlayCache.mu.Lock()
	defer overlayCache.mu.Unlock()
	if overlayCache.snap != nil && overlayCache.path == dbPath && overlayCache.stamp == stamp {
		return overlayCache.snap, nil
	}
	store, err := OpenVaultReadOnly(ctx, vaultPath)
	if err != nil {
		if !errors.Is(err, vault.ErrNotInitialized) && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("open vault: %w", err)
		}
		store = nil
	} else {
		defer func() { _ = store.Close() }()
	}
	snap, err := decodeOverlaySnapshot(store)
	if err != nil {
		return nil, err
	}
	overlayCache.path, overlayCache.stamp, overlayCache.snap = dbPath, stamp, snap
	return snap, nil
}

func decodeOverlaySnapshot(store *vault.Store) (*overlaySnapshot, error) {
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return nil, err
	}
	cat, err := LoadModelCatalog(store)
	if err != nil {
		return nil, err
	}
	tbl, err := LoadRoutingTable(store)
	if err != nil {
		return nil, err
	}
	rec, _ := LoadAgentRecords(store)
	var env map[string]string
	if store != nil {
		env, _ = store.AllEnv()
	}
	return &overlaySnapshot{reg: reg, cat: cat, tbl: tbl, records: rec, env: env}, nil
}
