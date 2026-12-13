package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/upstream"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

// reachRows is one snapshot of the reach store's ok rows; planning, the session set and the model picker share it,
// so one launch never acts on two versions of the matrix.
type reachRows struct {
	checks      []reach.Check
	cells       map[reach.CellID]bool
	byGWProfile map[route.ProfileID][]reach.Check
}

// reachCache holds the snapshot of the store as last read; the stamp covers the database and its write-ahead log.
var reachCache struct {
	mu    sync.Mutex
	path  string
	stamp [2]fileStamp
	rows  *reachRows
}

// walFileStamp ignores a zero-byte WAL file so read-only SQLite opens that create an empty -wal do not bust caches.
func walFileStamp(path string) fileStamp {
	st := statFileStamp(path)
	if st.size == 0 {
		return fileStamp{}
	}
	return st
}

// verifiedRows reads the ok rows once per process and again only when the store's files change, so a plan made
// inside the proxy does not open the database.
func verifiedRows(ctx context.Context) (*reachRows, error) {
	path := filepath.Join(paths.StateDir(), "providers", "reach.db")
	stamp := [2]fileStamp{statFileStamp(path), walFileStamp(path + "-wal")}
	reachCache.mu.Lock()
	defer reachCache.mu.Unlock()
	if reachCache.rows != nil && reachCache.path == path && reachCache.stamp == stamp {
		return reachCache.rows, nil
	}
	db, err := reachdb.OpenReadOnly(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("no verified profiles (%w); run claude-code gateway models --discover", err)
	}
	defer func() { _ = db.Close() }()
	checks, err := db.Verified(ctx)
	if err != nil {
		return nil, err
	}
	checks = dropSupersededGateway(checks)
	rows := &reachRows{
		checks:      checks,
		cells:       make(map[reach.CellID]bool, len(checks)),
		byGWProfile: make(map[route.ProfileID][]reach.Check),
	}
	for _, c := range checks {
		rows.cells[c.Cell.ID()] = true
		if prof, ok := aiGatewayCellProfile(c.Cell); ok {
			rows.byGWProfile[prof] = append(rows.byGWProfile[prof], c)
		}
	}
	reachCache.path, reachCache.rows, reachCache.stamp = path, rows, stamp
	return rows, nil
}

// dropSupersededGateway drops legacy databricks gateway rows of a profile whose ai-gateway mirror has rows of its own.
// Deprecated fallback (plan 2026-12-10 D2=a): the legacy group is read only until the mirror is discovered.
func dropSupersededGateway(checks []reach.Check) []reach.Check {
	native := map[route.ProfileID]bool{}
	for _, c := range checks {
		if c.Cell.Provider == route.ProviderAIGateway {
			native[c.Cell.Profile] = true
		}
	}
	if len(native) == 0 {
		return checks
	}
	return slices.DeleteFunc(checks, func(c reach.Check) bool {
		return c.Cell.Provider == route.ProviderDatabricks && c.Cell.Group == reach.GroupGateway &&
			native[registry.AIGatewayProfileID(c.Cell.Profile)]
	})
}

// loadVerifiedCells is the planner's view of the snapshot; a missing or unreadable store yields an empty set, which
// leaves every Databricks cell out rather than falling back to a listing.
func loadVerifiedCells(ctx context.Context) map[reach.CellID]bool {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return map[reach.CellID]bool{}
	}
	return rows.cells
}

// markCellUnserved records a runtime deprecated or unserved failure as CheckFail in reach.db so routing drops it.
// recordLimitHit appends each 429 or quota answer to providers/limit-hits.jsonl (report-only) for tuning hold_at.
func recordLimitHit(provDir string) func(route.Resolved, *upstream.CallError) {
	path := filepath.Join(provDir, "limit-hits.jsonl")
	var mu sync.Mutex
	return func(t route.Resolved, ce *upstream.CallError) {
		now := time.Now().UTC()
		hit := meter.SubscriptionLimitHit{
			Schema: meter.SubscriptionSchema, At: now, Provider: string(t.Provider), Profile: string(t.Profile),
			Model: string(t.Model), StatusCode: ce.StatusCode, Kind: string(ce.Kind), Reason: ce.Reason,
			RetryAfterS: int64(ce.RetryAfter / time.Second), Message: ce.Message,
			HeaderNames: upstream.HeaderNames(ce.Header), Limits: upstream.ReadSubscription(ce.Header, now),
		}
		slog.Info("proxy: limit answer recorded", "login", t.Login, "status", ce.StatusCode,
			"unified_status", hit.Limits.Status, "peak", hit.Limits.Peak(), "retry_after_s", hit.RetryAfterS)
		line, err := json.Marshal(hit)
		if err != nil {
			slog.Warn("proxy: limit hit not encoded", "error", err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			slog.Warn("proxy: limit hit not recorded", "path", path, "error", err)
			return
		}
		defer func() { _ = f.Close() }()
		if _, err := f.Write(append(line, '\n')); err != nil {
			slog.Warn("proxy: limit hit not recorded", "path", path, "error", err)
		}
	}
}

func markCellUnserved(stateDir string, reg *registry.Registry) func(route.Resolved, *upstream.CallError) {
	dbPath := filepath.Join(stateDir, "providers", "reach.db")
	return func(t route.Resolved, ce *upstream.CallError) {
		if !t.Provider.IsDatabricksWorkspace() || t.Profile == "" || t.Model == "" || ce == nil {
			return
		}
		spec, prof, ok := reg.Profile(t.Provider, t.Profile)
		if !ok {
			return
		}
		group := reach.GroupServing
		if t.Surface == route.SurfaceGateway {
			group = reach.GroupGateway
		}
		ep, err := registry.Endpoint(t, spec, prof)
		if err != nil {
			ep = t.Endpoint
		}
		chk := reach.Check{
			Schema: reach.MatrixSchema,
			Cell: reach.Cell{
				Provider: t.Provider, Profile: t.Profile, Group: group, Model: t.Model,
				Host: cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host),
				Auth: reach.AuthKind(spec.EffectiveAuth(prof).Kind),
			},
			Served: cmp.Or(t.Served, route.ModelID(t.DisplayModel())), Wire: t.Wire, Endpoint: ep,
			Status: reach.CheckFail, HTTPStatus: ce.StatusCode, ErrorKind: cmp.Or(ce.Reason, string(ce.Kind)),
			CheckedAt: time.Now().UTC(),
		}
		if chk.Complete() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		db, err := reachdb.Open(ctx, dbPath)
		if err != nil {
			return
		}
		defer func() { _ = db.Close() }()
		_ = db.Put(ctx, chk)
	}
}
