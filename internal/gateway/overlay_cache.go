package gateway

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
)

// overlaySnapshot holds the immutable read-only tables decoded from one vault state so a single launch or plan does
// not reopen vault-v1.db and re-decode shipped JSON defaults repeatedly.
type overlaySnapshot struct {
	reg         *registry.Registry
	cat         *models.Catalog
	tbl         *table.Table
	records     AgentRecords
	env         map[string]string
	hasVault    bool
	secretNames map[string]bool
	digest      string // overlayDigest of the rows decoded; "" when they could not all be read
}

var overlayCache struct {
	mu    sync.Mutex
	path  string
	stamp fileStamp
	snap  *overlaySnapshot
	// keepLast is the daemon's: a failed reload serves snap, logs once per run of failures and rests until retryAt.
	keepLast bool
	failed   bool
	retryAt  time.Time
}

// liveReloadRest spaces reload attempts after a failure, so an unreadable vault is not reopened on every hop.
const liveReloadRest = 2 * time.Second

// ResetOverlayCache drops the in-process vault snapshot after a caller outside this package writes the vault.
func ResetOverlayCache() { resetOverlayCache() }

// resetOverlayCache drops the in-process vault snapshot after an in-process write so same-second reads reload.
func resetOverlayCache() {
	overlayCache.mu.Lock()
	overlayCache.snap = nil
	overlayCache.stamp = fileStamp{}
	overlayCache.mu.Unlock()
}

// loadOverlaySnapshot opens vaultPath read-only at most once per (path, db file stamp) and decodes the provider
// registry, model catalog, routing table, agent records, non-secret env bucket, and secret names together.
func loadOverlaySnapshot(ctx context.Context, vaultPath string) (*overlaySnapshot, error) {
	dbPath := DefaultVaultPath(vaultPath)
	if pinned, ok := ctx.Value(pinnedKey{}).(*pinnedOverlay); ok && pinned.path == dbPath {
		return pinned.snap, nil // a proxied call plans and walks on the one snapshot the daemon pinned (D15)
	}
	stamp := statFileStamp(dbPath)
	overlayCache.mu.Lock()
	defer overlayCache.mu.Unlock()
	if overlayCache.snap != nil && overlayCache.path == dbPath && overlayCache.stamp == stamp {
		return overlayCache.snap, nil
	}
	keep := overlayCache.keepLast && overlayCache.snap != nil && overlayCache.path == dbPath
	if keep && time.Now().Before(overlayCache.retryAt) {
		return overlayCache.snap, nil
	}
	var prev *overlaySnapshot
	if overlayCache.path == dbPath {
		prev = overlayCache.snap
	}
	snap, err := readOverlaySnapshot(ctx, vaultPath, prev)
	if err != nil {
		if !keep {
			return nil, err
		}
		overlayCache.retryAt = time.Now().Add(liveReloadRest)
		if !overlayCache.failed {
			overlayCache.failed = true
			slog.Warn("proxy: config reload failed; serving the last good overlays", "error", err)
		}
		return overlayCache.snap, nil
	}
	if overlayCache.failed {
		overlayCache.failed = false
		slog.Info("proxy: config reload recovered")
	}
	overlayCache.path, overlayCache.stamp, overlayCache.snap = dbPath, stamp, snap
	return snap, nil
}

// readOverlaySnapshot decodes one vault state; only a missing vault file falls back to the shipped tables.
func readOverlaySnapshot(ctx context.Context, vaultPath string, prev *overlaySnapshot) (*overlaySnapshot, error) {
	store, err := OpenVaultReadOnly(ctx, vaultPath)
	if err != nil {
		if !errors.Is(err, vault.ErrNotInitialized) && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("open vault: %w", err)
		}
		store = nil
	} else {
		defer func() { _ = store.Close() }()
	}
	digest := overlayDigest(store)
	if prev != nil && digest != "" && digest == prev.digest {
		return prev, nil // only another bucket (a token mint, a backoff) moved the file: keep the decoded tables
	}
	snap, err := decodeOverlaySnapshot(store)
	if err != nil {
		return nil, err
	}
	snap.digest = digest
	return snap, nil
}

// overlayDigest hashes every row decodeOverlaySnapshot reads: all overlays, the env bucket and the secret names.
func overlayDigest(store *vault.Store) string {
	if store == nil {
		return ""
	}
	names, err := store.ListOverlays()
	env, envErr := store.AllEnv()
	secrets, secErr := store.ListSecrets()
	if err != nil || envErr != nil || secErr != nil {
		return ""
	}
	h := sha256.New()
	for _, name := range slices.Sorted(slices.Values(names)) {
		raw, _, err := store.GetOverlay(name)
		if err != nil {
			return ""
		}
		fmt.Fprintf(h, "o\x00%s\x00%d\x00%s", name, len(raw), raw)
	}
	for _, key := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(h, "e\x00%s\x00%d\x00%s", key, len(env[key]), env[key])
	}
	for _, name := range slices.Sorted(slices.Values(secrets)) {
		fmt.Fprintf(h, "s\x00%s\x00", name)
	}
	return string(h.Sum(nil))
}

// overlayLoaders are the readers' own decoders, so vault overlay --set stores only a document its reader accepts.
var overlayLoaders = map[string]func(raw []byte) error{
	"routing": func(raw []byte) error { _, err := table.LoadJSON(raw); return err },
	"models":  func(raw []byte) error { _, err := models.LoadJSON(raw); return err },
	registry.OverlayName: func(raw []byte) error {
		_, err := registry.Load(assets.ProviderDefaults(), raw)
		return err
	},
}

// checkOverlay runs the reader's loader on one named overlay; a name without a typed reader takes any JSON.
func checkOverlay(name string, raw []byte) error {
	if load, ok := overlayLoaders[name]; ok {
		return load(raw)
	}
	return nil
}

// warnRejectedOverlays names each stored overlay its reader falls back from; it runs once per vault file stamp.
func warnRejectedOverlays(store *vault.Store) {
	for _, name := range []string{"models", "routing"} {
		raw, ok, err := store.GetOverlay(name)
		if err != nil || !ok {
			continue
		}
		if err := checkOverlay(name, raw); err != nil {
			slog.Warn("gateway: stored overlay rejected; shipped defaults are in use", "overlay", name, "error", err)
		}
	}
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
	snap := &overlaySnapshot{reg: reg, cat: cat, tbl: tbl, records: rec}
	if store != nil {
		warnRejectedOverlays(store)
		snap.hasVault = true
		snap.env, _ = store.AllEnv()
		if names, lErr := store.ListSecrets(); lErr == nil {
			snap.secretNames = make(map[string]bool, len(names))
			for _, n := range names {
				snap.secretNames[n] = true
			}
		}
	}
	return snap, nil
}

// liveOverlay hands the daemon the current registry and catalog per call; seed serves until the first reload succeeds.
type liveOverlay struct {
	path string // resolved once: paths.VaultPath walks symlinks, too slow for several calls per hop
	seed *overlaySnapshot
	warn sync.Once
}

// newLiveOverlay seeds from the daemon's startup open and turns on last-good reloads for this process.
func newLiveOverlay(store *vault.Store, reg *registry.Registry) *liveOverlay {
	cat, err := LoadModelCatalog(store)
	if err != nil {
		slog.Warn("proxy: model catalog unreadable; model facts are relayed as sent", "error", err)
		cat = nil
	}
	overlayCache.mu.Lock()
	overlayCache.keepLast = true
	overlayCache.mu.Unlock()
	return &liveOverlay{path: DefaultVaultPath(""), seed: &overlaySnapshot{reg: reg, cat: cat}}
}

// snapshot costs one stat of vault-v1.db while the file is unchanged, and never returns nil.
func (l *liveOverlay) snapshot() *overlaySnapshot {
	snap, err := loadOverlaySnapshot(context.Background(), l.path)
	if err != nil {
		l.warn.Do(func() { slog.Warn("proxy: config never reloaded; serving the startup registry", "error", err) })
		return l.seed
	}
	return snap
}

func (l *liveOverlay) reg() *registry.Registry { return l.snapshot().reg }

// pinnedKey carries one call's overlay snapshot in its context; pinnedOverlay names the vault it was read from.
type pinnedKey struct{}

type pinnedOverlay struct {
	path string
	snap *overlaySnapshot
}

// pin satisfies daemon.Config.Pin: the call's context carries this moment's snapshot for the planner and the walk.
func (l *liveOverlay) pin(ctx context.Context) context.Context {
	return context.WithValue(ctx, pinnedKey{}, &pinnedOverlay{path: l.path, snap: l.snapshot()})
}

// snapshotFor is the call's pinned snapshot, else this moment's.
func (l *liveOverlay) snapshotFor(ctx context.Context) *overlaySnapshot {
	if pinned, ok := ctx.Value(pinnedKey{}).(*pinnedOverlay); ok {
		return pinned.snap
	}
	return l.snapshot()
}

// Profile satisfies upstream.Profiles, so each send resolves its endpoint and auth from the current registry.
func (l *liveOverlay) Profile(
	provider route.ProviderID, profile route.ProfileID,
) (registry.ProviderSpec, registry.ProfileSpec, bool) {
	return l.reg().Profile(provider, profile)
}

var defaultUsagePriceTable = sync.OnceValue(func() *price.Table {
	table, err := price.LoadJSON(assets.PriceDefaults())
	if err != nil {
		return price.DefaultTable()
	}
	return table
})

// UsagePriceTable is the embedded list-price table, or the built-in one when the embedded file does not load.
func UsagePriceTable() *price.Table {
	return defaultUsagePriceTable()
}

// usageSettler stamps the embedded list price on each proxy row before it reaches the ledger.
func usageSettler(sink price.Sink) price.Settler {
	return price.Settler{Next: sink, Table: UsagePriceTable()}
}
