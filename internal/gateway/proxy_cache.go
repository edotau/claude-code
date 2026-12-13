package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

const (
	proxyPlanCacheTTL = 2 * time.Second
	proxyPlanCacheCap = 256
)

// loginFiles are the providers/ planner inputs keyed by login; a row there changes only its provider's plans.
var loginFiles = [...]string{"quota.json", "login-state.json", "pool.json"}

type fileStamp struct {
	modNS int64
	size  int64
}

// proxyPlanStamp is what one cached plan was built from; logins holds one digest per loginFiles entry.
type proxyPlanStamp struct {
	bucket   int64
	overlay  string    // overlayDigest; a token mint or backoff moves the vault file but not this
	vault    fileStamp // only when the digest could not be read
	training fileStamp
	reach    [2]fileStamp
	logins   [len(loginFiles)]uint64
}

// loginDigest splits one login file by provider; shared covers rows naming no valid login, or an unreadable file.
type loginDigest struct {
	stamp  fileStamp
	shared uint64
	byProv map[route.ProviderID]uint64
}

// proxyPlanSnapshot is the state of every planner input at one moment, read before a plan is built.
type proxyPlanSnapshot struct {
	bucket   int64
	overlay  string
	vault    fileStamp
	training fileStamp
	reach    [2]fileStamp
	logins   [len(loginFiles)]loginDigest
}

type proxyPlanKey struct {
	agent         route.AgentID
	model         string
	profile       string
	surface       route.Surface
	targetProfile string
	claimProfiles string
	failover      string
	session       string
	multiProfile  bool
	interactive   bool
	noDispatch    bool
}

// proxyPlanEntry keeps the provider its plan is confined to ("" for any) and the stamp of that provider's inputs.
type proxyPlanEntry struct {
	plan  route.RoutePlan
	scope route.ProviderID
	stamp proxyPlanStamp
}

type proxyPlanCache struct {
	mu      sync.RWMutex
	entries map[proxyPlanKey]proxyPlanEntry

	digestMu sync.Mutex
	digests  [len(loginFiles)]loginDigest // reparsed only when a file's stat changes
}

func newProxyPlanCache() *proxyPlanCache {
	return &proxyPlanCache{entries: make(map[proxyPlanKey]proxyPlanEntry, 32)}
}

// planOverlayDigest is the overlay rows' digest, decoded at most once per vault file stamp; "" when unreadable.
func planOverlayDigest(ctx context.Context, vaultPath string) string {
	snap, err := loadOverlaySnapshot(ctx, vaultPath)
	if err != nil || snap == nil {
		return ""
	}
	return snap.digest
}

func statFileStamp(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{modNS: info.ModTime().UnixNano(), size: info.Size()}
}

func (c *proxyPlanCache) snapshot(ctx context.Context, stateDir, vaultPath string) proxyPlanSnapshot {
	provDir := filepath.Join(stateDir, "providers")
	reachPath := filepath.Join(provDir, "reach.db")
	snap := proxyPlanSnapshot{
		bucket:   time.Now().UnixNano() / int64(proxyPlanCacheTTL),
		overlay:  planOverlayDigest(ctx, vaultPath),
		training: statFileStamp(proc.TrainingHoldPath(stateDir)),
		reach:    [2]fileStamp{statFileStamp(reachPath), walFileStamp(reachPath + "-wal")},
	}
	if snap.overlay == "" {
		snap.vault = statFileStamp(vaultPath)
	}
	c.digestMu.Lock()
	defer c.digestMu.Unlock()
	for i, name := range loginFiles {
		path := filepath.Join(provDir, name)
		if st := statFileStamp(path); st != c.digests[i].stamp {
			c.digests[i] = digestLoginFile(path, st)
		}
		snap.logins[i] = c.digests[i]
	}
	return snap
}

// stamp drops other providers' rows; training.json only skips magnitude, and reach.db only gates Databricks.
func (s proxyPlanSnapshot) stamp(scope route.ProviderID) proxyPlanStamp {
	st := proxyPlanStamp{bucket: s.bucket, overlay: s.overlay, vault: s.vault}
	if scope == "" || scope == route.ProviderMagnitude {
		st.training = s.training
	}
	if scope == "" || scope.IsDatabricksWorkspace() {
		st.reach = s.reach
	}
	for i, d := range s.logins {
		if scope == "" {
			st.logins[i] = mixDigest(d.shared, uint64(d.stamp.modNS), uint64(d.stamp.size))
			continue
		}
		st.logins[i] = mixDigest(d.shared, d.byProv[scope])
	}
	return st
}

func mixDigest(parts ...uint64) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, p := range parts {
		for range 8 {
			h ^= p & 0xff
			h *= prime64
			p >>= 8
		}
	}
	return h
}

// loginRows holds the login-keyed fields of quota, login-state and pool files; schema and sequence feed no plan.
type loginRows struct {
	Slots        []json.RawMessage                 `json:"slots"`
	Last         map[route.LoginID]json.RawMessage `json:"last"`
	Holds        map[route.LoginID]json.RawMessage `json:"holds"`
	SurfaceHolds map[string]json.RawMessage        `json:"surface_holds"`
	Logins       map[route.LoginID]json.RawMessage `json:"logins"`
	// Subscription holds and Yields (quota.json) reorder hops like holds do.
	Subscriptions map[route.LoginID]json.RawMessage `json:"subscriptions"`
}

// digestLoginFile hashes each provider's rows apart; a missing file is empty, an unparsable one changes every scope.
func digestLoginFile(path string, st fileStamp) loginDigest {
	d := loginDigest{stamp: st}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d
	}
	var rows loginRows
	if err == nil {
		err = json.Unmarshal(raw, &rows)
	}
	if err != nil {
		h := fnv.New64a()
		_, _ = h.Write(raw)
		_, _ = h.Write([]byte(err.Error()))
		d.shared = h.Sum64()
		return d
	}
	acc := rowDigest{}
	for _, slot := range rows.Slots {
		var row struct {
			Login route.LoginID `json:"login"`
		}
		_ = json.Unmarshal(slot, &row) // an undecodable slot names no login, so it lands in shared
		acc.add("slot", row.Login, slot)
	}
	acc.addMap("last", rows.Last)
	acc.addMap("hold", rows.Holds)
	acc.addSurfaceMap("surface_hold", rows.SurfaceHolds)
	acc.addMap("login", rows.Logins)
	acc.addMap("subscription", rows.Subscriptions)
	d.shared, d.byProv = acc.sums()
	return d
}

// rowDigest gathers each provider's rows in a fixed order; the empty provider collects rows naming no valid login.
type rowDigest map[route.ProviderID][]byte

func (r rowDigest) add(kind string, login route.LoginID, raw []byte) {
	prov := route.ProviderID("")
	if login.Valid() {
		prov = login.Provider()
	}
	buf := append(r[prov], kind...)
	buf = append(append(buf, 0), login...)
	r[prov] = append(append(append(buf, 0), raw...), 0)
}

func (r rowDigest) addMap(kind string, rows map[route.LoginID]json.RawMessage) {
	logins := make([]route.LoginID, 0, len(rows))
	for login := range rows {
		logins = append(logins, login)
	}
	slices.Sort(logins)
	for _, login := range logins {
		r.add(kind, login, rows[login])
	}
}

func (r rowDigest) addSurfaceMap(kind string, rows map[string]json.RawMessage) {
	if len(rows) == 0 {
		return
	}
	keys := make([]string, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		loginPart, _, _ := strings.Cut(k, "|")
		buf := append([]byte(k), 0)
		buf = append(buf, rows[k]...)
		r.add(kind, route.LoginID(loginPart), buf)
	}
}

func (r rowDigest) sums() (shared uint64, byProv map[route.ProviderID]uint64) {
	byProv = make(map[route.ProviderID]uint64, len(r))
	for prov, buf := range r {
		h := fnv.New64a()
		_, _ = h.Write(buf)
		if prov == "" {
			shared = h.Sum64()
			continue
		}
		byProv[prov] = h.Sum64()
	}
	return shared, byProv
}

// planScope is the asked provider when a pinned, no-fallback pick (inventoryFilterFor) kept every hop on it, else "".
func planScope(asked route.ProviderID, plan route.RoutePlan) route.ProviderID {
	o := plan.Request.Overlay
	if asked == "" || o.Provider != asked || (o.Fallback != "" && o.Fallback != route.FallbackNone) {
		return ""
	}
	for _, h := range plan.Hops {
		if h.Route.Provider != asked || h.Route.Login.Provider() != asked {
			return ""
		}
	}
	for _, s := range plan.Skipped {
		if s.Route != "" && s.Route.Login().Provider() != asked {
			return ""
		}
	}
	return asked
}

func buildProxyPlanKey(
	agent route.AgentID, rf ResolveFlags, in daemon.PlanInput, multiProfile bool, gwEnv route.ProfileID,
) proxyPlanKey {
	interactive := in.Claims.Dispatch == ""
	session := rf.Session
	if interactive && rf.Profile == "" {
		session = ""
	}
	claimProfiles := ""
	if multiProfile && len(in.Claims.Profiles) > 0 {
		claimProfiles = joinProfileIDs(in.Claims.Profiles)
	}
	return proxyPlanKey{
		agent:         agent,
		model:         rf.Model,
		profile:       rf.Profile,
		surface:       in.Surface,
		targetProfile: string(gwEnv),
		claimProfiles: claimProfiles,
		session:       session,
		multiProfile:  multiProfile,
		interactive:   interactive,
		noDispatch:    in.Dispatch == "",
	}
}

func (c *proxyPlanCache) get(snap proxyPlanSnapshot, key proxyPlanKey) (route.RoutePlan, bool) {
	if c == nil {
		return route.RoutePlan{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[key]
	if !ok || e.stamp != snap.stamp(e.scope) {
		return route.RoutePlan{}, false
	}
	return cloneRoutePlan(e.plan), true
}

// put stamps plan with the snapshot taken before it was built, so a change made while planning still misses.
func (c *proxyPlanCache) put(snap proxyPlanSnapshot, key proxyPlanKey, scope route.ProviderID, plan route.RoutePlan) {
	if c == nil || len(plan.Hops) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= proxyPlanCacheCap {
		maps.DeleteFunc(c.entries, func(_ proxyPlanKey, e proxyPlanEntry) bool { return e.stamp != snap.stamp(e.scope) })
	}
	if len(c.entries) >= proxyPlanCacheCap {
		c.entries = make(map[proxyPlanKey]proxyPlanEntry, 32)
	}
	c.entries[key] = proxyPlanEntry{plan: trimCachedPlan(plan), scope: scope, stamp: snap.stamp(scope)}
}

// trimCachedPlan drops non-quota skip reasons: cached callers (admitClaimed, HeldRoutes) inspect only quota holds.
func trimCachedPlan(p route.RoutePlan) route.RoutePlan {
	p.Hops = slices.Clone(p.Hops)
	var quota []route.SkipReason
	for _, sk := range p.Skipped {
		if sk.Gate == "quota" {
			quota = append(quota, sk)
		}
	}
	p.Skipped = quota
	return p
}

func cloneRoutePlan(p route.RoutePlan) route.RoutePlan {
	p.Hops = slices.Clone(p.Hops)
	p.Skipped = slices.Clone(p.Skipped)
	return p
}
