package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/proxy/upstream"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

// reachRows is one snapshot of the reach store's ok rows, shared by planning, the session set and the model picker.
type reachRows struct {
	checks []reach.Check
	cells  map[reach.CellID]bool
}

// reachCache holds the snapshot of the store as last read; the stamp covers the database and its write-ahead log.
var reachCache struct {
	mu    sync.Mutex
	path  string
	stamp [2]fileStamp
	rows  *reachRows
	at    time.Time
	until time.Time
}

// walFileStamp ignores a zero-byte WAL file so read-only SQLite opens that create an empty -wal do not bust caches.
func walFileStamp(path string) fileStamp {
	st := statFileStamp(path)
	if st.size == 0 {
		return fileStamp{}
	}
	return st
}

// ResetReachCache drops the in-process reach.db snapshot after a caller outside this package writes it.
func ResetReachCache() { resetReachCache() }

// resetReachCache drops the in-process reach.db snapshot after a write so same-second reads reload.
func resetReachCache() {
	reachCache.mu.Lock()
	reachCache.rows = nil
	reachCache.stamp = [2]fileStamp{}
	reachCache.mu.Unlock()
}

// verifiedRows reuses current ok checks until the store changes or the earliest check expires.
func verifiedRows(ctx context.Context) (*reachRows, error) {
	return verifiedRowsAt(ctx, time.Now().UTC())
}

func verifiedRowsAt(ctx context.Context, now time.Time) (*reachRows, error) {
	path := filepath.Join(paths.StateDir(), "providers", "reach.db")
	stamp := [2]fileStamp{statFileStamp(path), walFileStamp(path + "-wal")}
	reachCache.mu.Lock()
	defer reachCache.mu.Unlock()
	if reachCache.rows != nil && reachCache.path == path && reachCache.stamp == stamp &&
		!now.Before(reachCache.at) && now.Before(reachCache.until) {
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
	rows, until := freshReachRows(checks, now)
	reachCache.path, reachCache.rows, reachCache.stamp = path, rows, stamp
	reachCache.at, reachCache.until = now, until
	return rows, nil
}

func freshReachRows(checks []reach.Check, now time.Time) (*reachRows, time.Time) {
	rows := &reachRows{cells: make(map[reach.CellID]bool, len(checks)*2)}
	until := now.Add(freshWindow)
	for _, c := range checks {
		if c.CheckedAt.After(now) {
			if c.CheckedAt.Before(until) {
				until = c.CheckedAt
			}
			continue
		}
		if c.Status != reach.CheckOK || now.Sub(c.CheckedAt) >= freshWindow {
			continue
		}
		rows.checks = append(rows.checks, c)
		indexVerifiedCheck(rows, c)
		if expires := c.CheckedAt.Add(freshWindow); expires.Before(until) {
			until = expires
		}
	}
	return rows, until
}

// indexVerifiedCheck records cell IDs for active reach.db rows, ignoring retired provider='ai-gateway' rows.
func indexVerifiedCheck(rows *reachRows, c reach.Check) {
	if c.Cell.Provider == route.ProviderAIGateway {
		return
	}
	rows.cells[c.Cell.ID()] = true
	rows.cells[c.Cell.PrincipalID()] = true
}

// PurgeLegacyDatabricksState removes retired ai-gateway, gw-*, and unconfigured Databricks entries under providers.
func PurgeLegacyDatabricksState(ctx context.Context, reg *registry.Registry) {
	if reg == nil || len(reg.AllProfiles(route.ProviderAIGateway)) > 0 {
		return
	}
	keep := map[route.ProfileID]bool{}
	for _, prof := range reg.AllProfiles(route.ProviderDatabricks) {
		keep[prof.ID] = true
	}
	if len(keep) == 0 {
		return
	}
	provDir := filepath.Join(paths.StateDir(), "providers")
	reachPath := filepath.Join(provDir, "reach.db")
	if _, err := os.Stat(reachPath); err == nil {
		if db, err := reachdb.Open(ctx, reachPath); err == nil {
			if n, _ := db.PurgeLegacyDatabricks(ctx, keep); n > 0 {
				resetReachCache()
			}
			_ = db.Close()
		}
	}
	_, _ = dbxServedCache().PurgeLegacyDatabricks(keep)
	quotaPath := filepath.Join(provDir, "quota.json")
	if _, err := os.Stat(quotaPath); err == nil {
		if tr, err := quota.NewTracker(quotaPath); err == nil {
			_, _ = tr.PurgeLegacyDatabricks(keep)
		}
	}
}

// verifiedForRegistry aliases legacy SP section rows (M2M.SourceSection / cli_profile) onto their workspace profile.
func verifiedForRegistry(reg *registry.Registry, base map[reach.CellID]bool) map[reach.CellID]bool {
	if reg == nil || len(base) == 0 {
		return base
	}
	spec, ok := reg.Provider(route.ProviderDatabricks)
	if !ok {
		return base
	}
	type aliasRule struct {
		prefix string
		dst    string
	}
	var rules []aliasRule
	dbxPre := string(route.ProviderDatabricks) + "·"
	for _, prof := range spec.Profiles {
		if prof.Disabled {
			continue
		}
		eff := spec.EffectiveAuth(prof)
		if eff.M2M != nil && eff.M2M.SourceSection != "" && eff.M2M.SourceSection != string(prof.ID) {
			rules = append(rules, aliasRule{prefix: dbxPre + eff.M2M.SourceSection + "/", dst: dbxPre + string(prof.ID) + "/"})
		}
		if cliProf, ok := prof.Options["cli_profile"].(string); ok && cliProf != "" && cliProf != string(prof.ID) {
			rules = append(rules, aliasRule{prefix: dbxPre + cliProf + "/", dst: dbxPre + string(prof.ID) + "/"})
		}
	}
	if len(rules) == 0 {
		return base
	}
	out := make(map[reach.CellID]bool, len(base))
	for id, v := range base {
		out[id] = v
		s := string(id)
		if !strings.HasPrefix(s, dbxPre) {
			continue
		}
		for _, rule := range rules {
			if rest, found := strings.CutPrefix(s, rule.prefix); found {
				out[reach.CellID(rule.dst+rest)] = v
			}
		}
	}
	return out
}

// loadVerifiedCells is the planner's view of the snapshot; a missing or unreadable store yields an empty set.
func loadVerifiedCells(ctx context.Context) map[reach.CellID]bool {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return map[reach.CellID]bool{}
	}
	return rows.cells
}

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

// markCellUnserved records a runtime deprecated or unserved failure as CheckFail in reach.db so routing drops it.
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
		authKind := cmp.Or(reach.AuthKind(t.PrincipalAuth()), reach.AuthKind(spec.EffectiveAuth(prof).Kind))
		chk := reach.Check{
			Schema: reach.MatrixSchema,
			Cell: reach.Cell{
				Provider: t.Provider, Profile: t.Profile, Group: group, Model: t.Model,
				Host: cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host),
				Auth: authKind,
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
		resetReachCache()
	}
}

// Renewal timing: renewLead exceeds renewMaxWait, so a backed-off daemon still retries before an ok row expires.
const (
	renewLead    = 48 * time.Hour
	renewStart   = 5 * time.Minute
	renewEvery   = time.Hour
	renewMaxWait = 24 * time.Hour
)

// renewDue is the principal cells of ok Databricks rows that expire within renewLead of now or already have.
func renewDue(rows []reach.Check, now time.Time) map[reach.CellID]bool {
	due := map[reach.CellID]bool{}
	for _, c := range rows {
		if c.Status == reach.CheckOK && c.Cell.Provider == route.ProviderDatabricks && now.Sub(c.CheckedAt) >= freshWindow-renewLead {
			due[c.Cell.PrincipalID()] = true
		}
	}
	return due
}

// renewChecks re-probes the ok rows due at now and returns how many it renewed and how many stay due.
func renewChecks(ctx context.Context, acq *auth.Acquirer, now time.Time) (renewed, left int, err error) {
	dbPath := filepath.Join(paths.StateDir(), "providers", "reach.db")
	stored, err := readStoredChecks(ctx, dbPath)
	due := renewDue(stored, now)
	if err != nil || len(due) == 0 {
		return 0, 0, err
	}
	began := time.Now()
	var errs []error
	for _, group := range []string{discoverServing, discoverGateway} {
		if !slices.ContainsFunc(stored, func(c reach.Check) bool { return due[c.Cell.PrincipalID()] && coversGroup(group, c.Cell) }) {
			continue
		}
		if _, _, err := discoverRows(ctx, route.ProviderDatabricks, "", group, discoverOpts{mode: discoverFull, due: due, acq: acq}); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", group, err))
		}
	}
	after, err := readStoredChecks(ctx, dbPath)
	for _, c := range after {
		if due[c.Cell.PrincipalID()] && c.Status == reach.CheckOK && !c.CheckedAt.Before(began) {
			renewed++
		}
	}
	return renewed, len(due) - renewed, errors.Join(append(errs, err)...)
}

// nextRenewWait is hourly after a clean pass and doubles up to renewMaxWait while any row stays due.
func nextRenewWait(wait time.Duration, clean bool) time.Duration {
	if clean {
		return renewEvery
	}
	return min(max(wait, renewEvery)*2, renewMaxWait)
}

// renewReachChecks is the daemon's loop that renews verified Databricks rows before they expire and drop their routes.
func renewReachChecks(ctx context.Context, acq *auth.Acquirer) {
	for wait := renewStart; ; {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		renewed, left, err := renewChecks(ctx, acq, time.Now().UTC())
		wait = nextRenewWait(wait, left == 0 && err == nil)
		if renewed+left > 0 || err != nil {
			slog.Info("proxy: databricks checks renewed", "renewed", renewed, "still_due", left, "next", wait, "error", err)
		}
	}
}
