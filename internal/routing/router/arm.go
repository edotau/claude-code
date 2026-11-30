package router

import (
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/routing/inflight"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/served"
)

// armPicks is state/harness/router/route-auto.json: when databricks:auto last picked each workspace (the tie-break).
type armPicks struct {
	Schema int                    `json:"schema"`
	Picked map[string]time.Time   `json:"picked"`
	Recent map[string][]time.Time `json:"recent,omitempty"` // picks inside armPendingWindow: load before a child registers
	// Roles is each role's last rotation pick per cell, keyed by RoleCell.Key: an untyped Claude dispatch's history.
	Roles map[string]map[string]time.Time `json:"roles,omitempty"`
	// Tiers is each tier's last rotation pick per slot (profile/model): cross-vendor spread history.
	Tiers map[string]map[string]time.Time `json:"tiers,omitempty"`
}

const armPicksSchema = 1

// armPendingWindow is how long a pick counts as load; a launched child registers its record well inside it.
var armPendingWindow = 20 * time.Second

var armPicksFormat = schemas.Register(schemas.Format{
	Name: "route-auto", Owner: "internal/routing/router", Kind: schemas.Cache, Version: armPicksSchema,
	Glob: armPicksFile,
	New:  func() any { return new(armPicks) },
	Keep: "rebuildable cache: it only breaks ties between equally loaded workspaces",
})

func armPicksFile() string { return filepath.Join(paths.StateDir(), "router", "route-auto.json") }

// WorkspaceQuery requires Findings, Unserved and Cooling; nil Live uses in-flight markers and live routes.
type WorkspaceQuery[F any] struct {
	Provider         string // provider group to rank; empty defaults to databricks
	AgentName, Model string
	StickyKey        string // when non-empty, prefers one deterministic healthy sibling for prefix-cache locality
	Strict           bool
	PreferFresh      bool // a fresh served listing beats a stale one before load (after cooling)
	Tried            []string
	Pending          map[string]int
	Findings         func(*providers.Provider, string, string, time.Time) []F
	Unserved         func(string, []F) error
	Cooling          func(*providers.Provider, time.Time) bool
	Live             func([]*providers.Provider) map[string]int
}

// PickWorkspaceAndStamp claims a workspace; only real dispatches should advance the tie-break stamp.
func PickWorkspaceAndStamp[F any](reg *providers.Registry, q WorkspaceQuery[F], now time.Time) (name string, live int, skipped []F, err error) {
	order, live, skipped, err := pickAndStamp(reg, q, now)
	if err != nil {
		return "", 0, skipped, err
	}
	return order[0], live, skipped, nil
}

func pickAndStamp[F any](reg *providers.Registry, q WorkspaceQuery[F], now time.Time) (order []string, live int, skipped []F, err error) {
	usable, skipped, err := workspaceCandidates(reg, q, now)
	if err != nil {
		return nil, 0, skipped, err
	}
	cooling := workspaceCooling(usable, q, now)
	stale := workspaceStale(usable, q, now)
	load := workspaceLoad(usable, q) // the marker and record scans stay out of the stamp lock
	rankFrom := func() armPicks {
		picks := readArmPicks()
		rankWorkspaces(usable, cooling, stale, pendingLoad(load, &picks, now), picks, q.StickyKey)
		order, live = names(usable), load[usable[0].Name]
		return picks
	}
	pick := func() error {
		picks := rankFrom()
		stamp := newestStamp(picks, now)
		picks.Picked[order[0]] = stamp
		picks.Recent[order[0]] = append(picks.Recent[order[0]], stamp)
		return writeArmPicks(picks)
	}
	if err := paths.WithFileLock(armPicksFile(), pick); len(order) == 0 && err != nil { // no lock: rank read-only, unstamped
		rankFrom()
	}
	if q.Pending != nil {
		q.Pending[order[0]]++
	}
	return order, live, skipped, nil
}

// newestStamp is now, nudged past every stored stamp: concurrent callers can acquire the lock out of timestamp order.
func newestStamp(picks armPicks, now time.Time) time.Time {
	stamp := now
	for _, at := range picks.Picked {
		if !stamp.After(at) {
			stamp = at.Add(time.Nanosecond)
		}
	}
	return stamp
}

// pendingLoad is load plus each workspace's picks inside armPendingWindow; it prunes picks.Recent to that window.
func pendingLoad(load map[string]int, picks *armPicks, now time.Time) map[string]int {
	counts := maps.Clone(load)
	if counts == nil {
		counts = map[string]int{}
	}
	recent := map[string][]time.Time{}
	for n, ats := range picks.Recent {
		for _, at := range ats {
			if d := now.Sub(at); d < armPendingWindow && d > -armPendingWindow {
				recent[n] = append(recent[n], at)
				counts[n]++
			}
		}
	}
	picks.Recent = recent
	return counts
}

func names(ps []*providers.Provider) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Name
	}
	return out
}

// RankWorkspaces reads load and stamps without claiming a workspace or changing Pending.
func RankWorkspaces[F any](reg *providers.Registry, q WorkspaceQuery[F], now time.Time) ([]string, []F, error) {
	usable, skipped, err := workspaceCandidates(reg, q, now)
	if err != nil {
		return nil, skipped, err
	}
	picks := readArmPicks()
	rankWorkspaces(usable, workspaceCooling(usable, q, now), workspaceStale(usable, q, now), pendingLoad(workspaceLoad(usable, q), &picks, now), picks, q.StickyKey)
	return names(usable), skipped, nil
}

func workspaceStale[F any](ps []*providers.Provider, q WorkspaceQuery[F], now time.Time) map[string]bool {
	stale := map[string]bool{}
	if !q.PreferFresh {
		return stale
	}
	for _, p := range ps {
		if p.Preset == providers.PresetDatabricks {
			_, fresh := served.Fresh(p.Name, now)
			stale[p.Name] = !fresh
		}
	}
	return stale
}

func workspaceCooling[F any](ps []*providers.Provider, q WorkspaceQuery[F], now time.Time) map[string]bool {
	cooling := map[string]bool{}
	for _, p := range ps {
		cooling[p.Name] = q.Cooling(p, now)
	}
	return cooling
}

func workspaceLoad[F any](ps []*providers.Provider, q WorkspaceQuery[F]) map[string]int {
	counts := map[string]int{}
	load := q.Live
	if load == nil {
		load = liveByWorkspace
	}
	maps.Copy(counts, load(ps))
	for n, c := range q.Pending {
		counts[n] += c
	}
	return counts
}

func rankWorkspaces(ps []*providers.Provider, cooling, stale map[string]bool, counts map[string]int, picks armPicks, stickyKey string) map[string]int {
	dead := map[string]bool{}
	for _, p := range ps {
		dead[p.Name] = LoginDead(p)
	}
	host := armHost()
	slices.SortFunc(ps, func(a, b *providers.Provider) int {
		if stickyKey != "" {
			return cmp.Or(
				cmp.Compare(rank(dead[a.Name]), rank(dead[b.Name])),
				cmp.Compare(rank(cooling[a.Name]), rank(cooling[b.Name])),
				cmp.Compare(rank(stale[a.Name]), rank(stale[b.Name])),
				cmp.Compare(counts[a.Name], counts[b.Name]),
				cmp.Compare(hostTie(stickyKey, a.Name), hostTie(stickyKey, b.Name)),
				cmp.Compare(a.Name, b.Name),
			)
		}
		return cmp.Or(
			cmp.Compare(rank(dead[a.Name]), rank(dead[b.Name])),
			cmp.Compare(rank(cooling[a.Name]), rank(cooling[b.Name])),
			cmp.Compare(rank(stale[a.Name]), rank(stale[b.Name])), // set only under PreferFresh: auto needs a listing
			cmp.Compare(counts[a.Name], counts[b.Name]),
			picks.Picked[a.Name].Compare(picks.Picked[b.Name]),
			cmp.Compare(hostTie(host, a.Name), hostTie(host, b.Name)),
			cmp.Compare(a.Name, b.Name),
		)
	})
	return counts
}

// armHost seeds the cold-start tie-break, so two machines with no stamps prefer different workspaces.
var armHost = func() string {
	if h, ok := os.LookupEnv("HARNESS_ARM_HOST"); ok { // set empty by hermetic tests: no salt, name order
		return h
	}
	h, _ := os.Hostname()
	return h
}

func hostTie(host, name string) uint64 {
	if host == "" {
		return 0
	}
	h := fnv.New64a()
	h.Write([]byte(host + "\x00" + name))
	return h.Sum64()
}

// LoginDead reports a recorded dead user login with no service principal to cover it: a pick of p would use that login.
func LoginDead(p *providers.Provider) bool {
	_, dead := providers.LoginStatus(p)
	return dead && !providers.SPPresent(p)
}

// OwnLoginState is the agent CLI's own sign-in from local state; the agent package sets it (it imports router).
var OwnLoginState = func(agent string) providers.AuthState { return providers.AuthState{Err: errors.New("unknown")} }

// RowNotReady is why p's account cannot run now from stored facts only (no network); "" when ready or unknown.
func RowNotReady(p *providers.Provider) string {
	switch {
	case p == nil:
		return "is no registry row"
	case p.Options.Disabled:
		return "is disabled"
	case !providers.CredentialPresent(p):
		return "has no credential"
	case LoginDead(p):
		return "login is dead"
	case p.Auth.Login == "":
		return ""
	}
	// a failed local probe is unknown, never logged out
	if st := OwnLoginState(p.Auth.Login); !st.Present && st.Err == nil {
		return "is not signed in (" + p.Auth.Login + " login)"
	}
	return ""
}

func workspaceCandidates[F any](reg *providers.Registry, q WorkspaceQuery[F], now time.Time) ([]*providers.Provider, []F, error) {
	usable, skipped := armCandidates(reg, q, q.Model, now)
	if len(usable) == 0 && q.Model != "" {
		others, othersSkipped := armCandidates(reg, q, "", now)
		if q.Strict && len(others) > 0 {
			return nil, skipped, q.Unserved(q.Model, skipped)
		}
		usable, skipped = others, othersSkipped
	}
	if len(usable) == 0 {
		if q.Provider != "" && q.Provider != providers.GroupDatabricks {
			return nil, skipped, errors.New("overlay " + q.Provider + ":auto: no " + q.Provider + " profile passes the preflight (claude-code doctor)")
		}
		return nil, skipped, errors.New("overlay databricks·auto: no Databricks workspace passes the preflight (claude-code doctor)")
	}
	return usable, skipped, nil
}

// rank orders false before true.
func rank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// readArmPicks is the stored stamps; a missing, unreadable or other-version file is an empty table.
func readArmPicks() armPicks {
	picks := armPicks{}
	if raw, err := os.ReadFile(armPicksFile()); err != nil || !schemas.DecodeOK(armPicksFormat, raw, &picks) {
		picks = armPicks{}
	}
	if picks.Picked == nil {
		picks.Picked = map[string]time.Time{}
	}
	picks.Schema = armPicksSchema
	return picks
}

// Key is c's history key in route-auto.json: provider/model.
func (c RoleCell) Key() string { return c.Provider + "/" + c.Model }

// roleLockWait bounds a dispatch's wait for the pick lock; past it the pick ranks read-only and goes unstamped.
const roleLockWait = 5 * time.Second

// withPickLock runs rank on picks under the pick lock (or read-only when !stamp), then records and writes if stamped.
func withPickLock(stamp bool, rank, record func(*armPicks)) error {
	if !stamp {
		picks := readArmPicks()
		rank(&picks)
		return nil
	}
	ranked := false
	err := paths.WithFileLockWithin(armPicksFile(), roleLockWait, func() error {
		picks := readArmPicks()
		rank(&picks)
		ranked = true
		record(&picks)
		return writeArmPicks(picks)
	})
	if err != nil && !ranked { // no lock: rank read-only, unstamped
		picks := readArmPicks()
		rank(&picks)
	}
	return err
}

func stampBucket(buckets map[string]map[string]time.Time, bucket, key string, now time.Time) (map[string]map[string]time.Time, time.Time) {
	out := maps.Clone(buckets)
	if out == nil {
		out = map[string]map[string]time.Time{}
	}
	hist := maps.Clone(out[bucket])
	if hist == nil {
		hist = map[string]time.Time{}
	}
	stamp := newestStamp(armPicks{Picked: out[bucket]}, now) // a later pick always ranks after
	hist[key] = stamp
	out[bucket] = hist
	return out, stamp
}

// PickRoleCell is role's least-recently-picked cell of cells (ties in cells order); stamp records it under the lock.
func PickRoleCell(role Role, cells []RoleCell, stamp bool, now time.Time) (RoleCell, error) {
	if len(cells) == 0 {
		return RoleCell{}, errors.New("no role cell to pick")
	}
	var pick RoleCell
	err := withPickLock(stamp, func(picks *armPicks) {
		hist := picks.Roles[string(role)]
		pick = slices.MinFunc(cells, func(a, b RoleCell) int { return hist[a.Key()].Compare(hist[b.Key()]) })
	}, func(picks *armPicks) {
		picks.Roles, _ = stampBucket(picks.Roles, string(role), pick.Key(), now)
	})
	return pick, err
}

func tierKeyProfile(key string) string {
	prof, _, _ := strings.Cut(key, "/")
	return prof
}

// PickTierKey picks the lowest-load (live + pending burst), least-recently-picked key; profLoad is keyed by profile.
func PickTierKey(tier string, keys []string, profLoad map[string]int, stamp bool, now time.Time) (string, error) {
	if len(keys) == 0 {
		return "", errors.New("no tier slot to pick")
	}
	var pick string
	err := withPickLock(stamp, func(picks *armPicks) {
		counts := pendingLoad(profLoad, picks, now)
		hist := picks.Tiers[tier]
		pick = slices.MinFunc(keys, func(a, b string) int {
			if c := cmp.Compare(counts[tierKeyProfile(a)], counts[tierKeyProfile(b)]); c != 0 {
				return c
			}
			return hist[a].Compare(hist[b])
		})
	}, func(picks *armPicks) {
		var ts time.Time
		picks.Tiers, ts = stampBucket(picks.Tiers, tier, pick, now)
		prof := tierKeyProfile(pick)
		picks.Recent[prof] = append(picks.Recent[prof], ts) // reserve load inside armPendingWindow for burst dispatches
	})
	return pick, err
}

// TierLiveLoad returns current live inflight counts keyed by profile name for the given profiles.
func TierLiveLoad(reg *providers.Registry, profiles []string) map[string]int {
	if reg == nil || len(profiles) == 0 {
		return nil
	}
	var ps []*providers.Provider
	seen := map[string]bool{}
	for _, name := range profiles {
		if p := reg.Row(name); p != nil && !seen[name] {
			seen[name] = true
			ps = append(ps, p)
		}
	}
	return liveByWorkspace(ps)
}

// RoleProviderOf is the ClaudeProviders name of registry row: its group, or <group>-<row> for a workspace; "" for none.
func RoleProviderOf(reg *providers.Registry, row string) string {
	p := reg.Row(row)
	if p == nil || !slices.Contains(providers.ProviderKeys(), p.Provider) {
		return ""
	}
	if p.Preset != "" {
		return p.Provider + "-" + row
	}
	return p.Provider
}

// RoleRows is the registry rows behind ClaudeProviders name provider, in registry order.
func RoleRows(reg *providers.Registry, provider string) []string {
	var out []string
	if reg == nil {
		return nil
	}
	for _, group := range providers.ProviderKeys() {
		for _, row := range reg.ProfilesOf(group) {
			if RoleProviderOf(reg, row) == provider {
				out = append(out, row)
			}
		}
	}
	return out
}

// writeArmPicks skips fsync: the stamp is advisory, and a lost one after a power cut only re-picks.
func writeArmPicks(picks armPicks) error { return paths.WriteJSONNoSync(armPicksFile(), picks) }

// armCandidates splits reg's profiles in q.Provider (default databricks, none in tried) by Findings: usable, skipped.
func armCandidates[F any](reg *providers.Registry, q WorkspaceQuery[F], model string, now time.Time) (usable []*providers.Provider, skipped []F) {
	group := cmp.Or(q.Provider, providers.GroupDatabricks)
	rows := []*providers.Provider{}
	for _, n := range slices.Sorted(maps.Keys(reg.Providers)) {
		p := reg.Providers[n]
		if slices.Contains(q.Tried, n) {
			continue
		}
		if group == providers.GroupDatabricks {
			if p.Preset == providers.PresetDatabricks {
				rows = append(rows, p)
			}
		} else if p.Provider == group {
			rows = append(rows, p)
		}
	}
	// each workspace's probes are independent network calls: run them side by side, results in row order
	findings, err := parallel.Map(context.Background(), rows, refreshConcurrency, func(_ context.Context, p *providers.Provider) ([]F, error) {
		return q.Findings(p, q.AgentName, model, now), nil
	})
	parallel.Rethrow(err)
	for i, p := range rows {
		if fs := findings[i]; len(fs) > 0 {
			skipped = append(skipped, fs[0])
			continue
		}
		usable = append(usable, p)
	}
	return usable, skipped
}

// liveByWorkspace is each workspace's live load: in-flight markers on its account plus alive records routed to it.
func liveByWorkspace(ps []*providers.Provider) map[string]int {
	var routed map[route.Route]int
	done := make(chan struct{})
	go func() {
		defer close(done)
		routed = inflight.LiveRoutes()
	}()
	snap := inflight.Count()
	<-done
	out := map[string]int{}
	for _, p := range ps {
		out[p.Name] = snap.Per[AccountOf(p)] + routed[route.Route{Provider: cmp.Or(p.Provider, RouteDatabricks), Profile: p.Name}]
	}
	return out
}
