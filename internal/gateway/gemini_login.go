package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/store/vault"
)

const (
	agyUsageTimeout      = 2500 * time.Millisecond
	agyQuotaCacheTTL     = 60 * time.Second
	defaultAgyMinQuota   = 0.005
	defaultAgyHoldWindow = 15 * time.Minute
)

type agyQuotaSnapshot struct {
	probedAt                time.Time
	signedOut               bool
	exhausted               bool
	remaining               float64
	resetUntil              time.Time
	nextReset               time.Time
	fiveHourRemaining       float64
	fiveHourReset           time.Time
	fiveHourPresent         bool
	weeklyRemaining         float64
	weeklyReset             time.Time
	weeklyPresent           bool
	claudeRemaining         float64
	claudeExhausted         bool
	claudeResetUntil        time.Time
	claudeNextReset         time.Time
	claudePresent           bool
	claudeFiveHourRemaining float64
	claudeFiveHourReset     time.Time
	claudeFiveHourPresent   bool
	claudeWeeklyRemaining   float64
	claudeWeeklyReset       time.Time
	claudeWeeklyPresent     bool
}

func newAgyQuotaSnapshot(now time.Time) agyQuotaSnapshot {
	return agyQuotaSnapshot{
		probedAt:                now,
		remaining:               1,
		fiveHourRemaining:       1,
		weeklyRemaining:         1,
		claudeRemaining:         1,
		claudeFiveHourRemaining: 1,
		claudeWeeklyRemaining:   1,
	}
}

// probeAgyUsage executes `agy usage --json`; tests swap it for deterministic quota and sign-in simulation.
var probeAgyUsage = defaultProbeAgyUsage

var agyQuotaCache struct {
	mu   sync.Mutex
	snap agyQuotaSnapshot
}

var agyQuotaRefreshing atomic.Bool

type agyQuotaDisk struct {
	Schema    int       `json:"schema"`
	ProbedAt  time.Time `json:"probed_at"`
	SignedOut bool      `json:"signed_out,omitempty"`
	Raw       []byte    `json:"raw,omitempty"`
}

func defaultAgyProbeActive() bool {
	return reflect.ValueOf(probeAgyUsage).Pointer() == reflect.ValueOf(defaultProbeAgyUsage).Pointer()
}

func agyQuotaDiskPath() string {
	return filepath.Join(paths.StateDir(), "providers", "agy-quota.json")
}

func loadAgyQuotaDisk(now time.Time) (agyQuotaSnapshot, time.Duration, bool) {
	raw, err := os.ReadFile(agyQuotaDiskPath())
	if err != nil {
		return agyQuotaSnapshot{}, 0, false
	}
	var disk agyQuotaDisk
	if json.Unmarshal(raw, &disk) != nil || disk.Schema != 1 || disk.ProbedAt.IsZero() {
		return agyQuotaSnapshot{}, 0, false
	}
	age := now.Sub(disk.ProbedAt)
	if age < 0 || age >= defaultAgyHoldWindow {
		return agyQuotaSnapshot{}, age, false
	}
	snap := newAgyQuotaSnapshot(disk.ProbedAt)
	if disk.SignedOut {
		snap.signedOut = true
	} else if len(disk.Raw) > 0 {
		snap = parseAgyUsageQuota(disk.Raw, disk.ProbedAt, minAgyGeminiQuota())
	}
	return snap, age, true
}

func saveAgyQuotaDisk(now time.Time, raw []byte, signedOut bool) {
	path := agyQuotaDiskPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	doc, err := json.Marshal(agyQuotaDisk{Schema: 1, ProbedAt: now.UTC(), SignedOut: signedOut, Raw: raw})
	if err != nil {
		return
	}
	_ = fsx.WriteAtomic(path, doc, 0o600)
}

func refreshAgyQuotaAsync() {
	if !agyQuotaRefreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer agyQuotaRefreshing.Store(false)
		now := time.Now()
		raw, ran, err := defaultProbeAgyUsage(context.Background())
		if !ran {
			return
		}
		snap := newAgyQuotaSnapshot(now)
		if err != nil {
			snap.signedOut = true
		} else if len(raw) > 0 {
			snap = parseAgyUsageQuota(raw, now, minAgyGeminiQuota())
		}
		saveAgyQuotaDisk(now, raw, snap.signedOut)
		agyQuotaCache.mu.Lock()
		agyQuotaCache.snap = snap
		agyQuotaCache.mu.Unlock()
	}()
}

func defaultProbeAgyUsage(ctx context.Context) ([]byte, bool, error) {
	bin, err := agyHubBinPath()
	if err != nil || bin == "" {
		return nil, false, nil
	}
	pctx, cancel := context.WithTimeout(ctx, agyUsageTimeout)
	defer cancel()
	res, runErr := proc.Run(pctx, proc.Spec{Name: bin, Args: []string{"usage", "--json"}, Grace: 500 * time.Millisecond})
	if runErr != nil || res.ExitCode != 0 {
		return nil, true, cmp.Or(runErr, os.ErrPermission)
	}
	return res.Stdout, true, nil
}

func cachedAgyQuota(ctx context.Context, now time.Time) agyQuotaSnapshot {
	agyQuotaCache.mu.Lock()
	if !agyQuotaCache.snap.probedAt.IsZero() && now.Sub(agyQuotaCache.snap.probedAt) < agyQuotaCacheTTL {
		snap := agyQuotaCache.snap
		agyQuotaCache.mu.Unlock()
		return snap
	}
	agyQuotaCache.mu.Unlock()

	diskAllowed := defaultAgyProbeActive()
	if diskAllowed {
		if snap, age, ok := loadAgyQuotaDisk(now); ok {
			agyQuotaCache.mu.Lock()
			agyQuotaCache.snap = snap
			agyQuotaCache.mu.Unlock()
			if age >= agyQuotaCacheTTL {
				refreshAgyQuotaAsync()
			}
			return snap
		}
	}

	raw, ran, err := probeAgyUsage(ctx)
	snap := newAgyQuotaSnapshot(now)
	if ran && err != nil {
		snap.signedOut = true
	} else if ran && len(raw) > 0 {
		snap = parseAgyUsageQuota(raw, now, minAgyGeminiQuota())
	}
	if diskAllowed && ran {
		saveAgyQuotaDisk(now, raw, snap.signedOut)
	}

	agyQuotaCache.mu.Lock()
	agyQuotaCache.snap = snap
	agyQuotaCache.mu.Unlock()
	return snap
}

func minAgyGeminiQuota() float64 {
	if raw := strings.TrimSpace(os.Getenv("AGY_GEMINI_MIN_QUOTA")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 && v <= 1 {
			return v
		}
	}
	return defaultAgyMinQuota
}

type agyUsageDoc struct {
	Command struct {
		Data struct {
			Groups []struct {
				Name    string `json:"name"`
				Buckets []struct {
					ID                string   `json:"id"`
					RemainingFraction *float64 `json:"remaining_fraction"`
					ResetTime         string   `json:"reset_time"`
				} `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

func parseAgyUsageQuota(raw []byte, now time.Time, threshold float64) agyQuotaSnapshot {
	snap := newAgyQuotaSnapshot(now)
	var doc agyUsageDoc
	if json.Unmarshal(raw, &doc) != nil {
		return snap
	}
	for _, g := range doc.Command.Data.Groups {
		name := strings.ToLower(g.Name)
		for _, b := range g.Buckets {
			id := strings.ToLower(b.ID)
			if b.RemainingFraction == nil {
				continue
			}
			frac, reset := *b.RemainingFraction, strings.TrimSpace(b.ResetTime)
			recordAgyWindow(&snap, id, frac, reset)
			switch {
			case strings.Contains(name, "gemini") || strings.HasPrefix(id, "gemini-"):
				applyAgyBucket(&snap.remaining, &snap.exhausted, &snap.resetUntil, &snap.nextReset, frac, reset, threshold)
			case strings.Contains(name, "claude") || strings.HasPrefix(id, "3p-"):
				snap.claudePresent = true
				applyAgyBucket(&snap.claudeRemaining, &snap.claudeExhausted, &snap.claudeResetUntil, &snap.claudeNextReset, frac, reset, threshold)
			}
		}
	}
	if snap.exhausted && !snap.resetUntil.After(now) {
		snap.resetUntil = now.Add(defaultAgyHoldWindow)
	}
	if snap.claudeExhausted && !snap.claudeResetUntil.After(now) {
		snap.claudeResetUntil = now.Add(defaultAgyHoldWindow)
	}
	return snap
}

func recordAgyWindow(snap *agyQuotaSnapshot, id string, frac float64, reset string) {
	ts, err := time.Parse(time.RFC3339, reset)
	if err != nil {
		ts = time.Time{}
	}
	switch id {
	case "gemini-5h":
		snap.fiveHourRemaining, snap.fiveHourReset, snap.fiveHourPresent = frac, ts, true
	case "gemini-weekly":
		snap.weeklyRemaining, snap.weeklyReset, snap.weeklyPresent = frac, ts, true
	case "3p-5h":
		snap.claudeFiveHourRemaining, snap.claudeFiveHourReset, snap.claudeFiveHourPresent = frac, ts, true
	case "3p-weekly":
		snap.claudeWeeklyRemaining, snap.claudeWeeklyReset, snap.claudeWeeklyPresent = frac, ts, true
	}
}

// geminiOverWeeklyPace reports true when weekly Gemini usage exceeds elapsed linear 7d time by >5 percentage points.
func (s agyQuotaSnapshot) geminiOverWeeklyPace(now time.Time) bool {
	if !s.weeklyPresent || s.weeklyReset.IsZero() || !s.weeklyReset.After(now) {
		return false
	}
	const week = 7 * 24 * time.Hour
	left := min(s.weeklyReset.Sub(now), week)
	elapsed := 1 - float64(left)/float64(week)
	return (1 - s.weeklyRemaining) > elapsed+0.05
}

// geminiRotationWeight scales Gemini rotation weight down heavily when over weekly pace or <75% remaining.
func (s agyQuotaSnapshot) geminiRotationWeight(now time.Time, offset bool) float64 {
	if !offset {
		return s.remaining
	}
	if s.geminiOverWeeklyPace(now) || s.remaining < 0.75 {
		return s.remaining * 0.15
	}
	return s.remaining * 0.5
}

// applyAgyBucket folds one bucket into its quota group: the lowest fraction wins and the latest reset holds.
func applyAgyBucket(
	remaining *float64, exhausted *bool, resetUntil, nextReset *time.Time, frac float64, reset string, threshold float64,
) {
	ts, hasTS := time.Parse(time.RFC3339, reset)
	if frac < *remaining {
		*remaining = frac
		*nextReset = time.Time{}
		if hasTS == nil {
			*nextReset = ts
		}
	} else if frac == *remaining && nextReset.IsZero() && hasTS == nil {
		*nextReset = ts
	}
	if frac > threshold {
		return
	}
	*exhausted = true
	if hasTS == nil && ts.After(*resetUntil) {
		*resetUntil = ts
	}
}

func agyQuotaCached() bool {
	agyQuotaCache.mu.Lock()
	defer agyQuotaCache.mu.Unlock()
	return !agyQuotaCache.snap.probedAt.IsZero()
}

// maybeApplyAgyGeminiQuota probes `agy usage --json` only when a Gemini or Google inventory is being built.
func maybeApplyAgyGeminiQuota(
	ctx context.Context, reg *registry.Registry, cat *models.Catalog,
	logins map[route.LoginID]reach.LoginState, now time.Time, filter inventoryFilter,
) {
	if filter.reaches(route.ProviderGoogle) && (filter.agent == route.AgentGemini || filter.provider == route.ProviderGoogle || agyQuotaCached()) {
		applyAgyGeminiQuota(ctx, reg, cat, logins, now)
	}
}

// agyClaudeModels are the Google AI Ultra Claude 3p models agy serves from its Claude bucket.
var agyClaudeModels = []route.ModelID{"claude-opus-5-5", "claude-sonnet-5-5"}

// isAgyProfile reports whether prof is an enabled Google profile backed by the agy CLI.
func isAgyProfile(spec registry.ProviderSpec, prof registry.ProfileSpec) bool {
	eff := spec.EffectiveAuth(prof)
	return spec.ID == route.ProviderGoogle && !prof.Disabled && statusOnlyCLI(spec, prof) &&
		len(eff.AuthCommand) > 0 && eff.AuthCommand[0] == "agy"
}

// agyTargets lists the enabled Google profiles whose status comes from the agy CLI.
func agyTargets(reg *registry.Registry) []registry.ProfileSpec {
	spec, ok := reg.Provider(route.ProviderGoogle)
	if !ok || spec.Disabled {
		return nil
	}
	var targets []registry.ProfileSpec
	for _, prof := range reg.Accounts(route.ProviderGoogle) {
		if isAgyProfile(spec, prof) {
			targets = append(targets, prof)
		}
	}
	return targets
}

// applyAgyGeminiQuota stamps in-memory sign-in or quota holds onto Google agy CLI profiles from `agy usage --json`.
func applyAgyGeminiQuota(
	ctx context.Context, reg *registry.Registry, cat *models.Catalog,
	logins map[route.LoginID]reach.LoginState, now time.Time,
) {
	targets := agyTargets(reg)
	if len(targets) == 0 {
		return
	}
	snap := cachedAgyQuota(ctx, now)
	if !snap.signedOut && !snap.exhausted && !snap.claudeExhausted {
		return
	}
	var geminiIDs []route.ModelID
	for _, m := range catalogGeminiModels(cat) {
		geminiIDs = append(geminiIDs, m.ID)
	}
	for _, prof := range targets {
		login := route.ProviderGoogle.Login(prof.ID)
		st := logins[login]
		st.Login, st.Provider, st.Profile = login, route.ProviderGoogle, prof.ID
		if snap.signedOut {
			st.Health = reach.HealthUnconfigured
			logins[login] = st
			continue
		}
		if snap.exhausted {
			holdAgyModels(&st, geminiIDs, snap.resetUntil, now, "agy Gemini quota exhausted")
		}
		if snap.claudeExhausted || (snap.exhausted && !snap.claudePresent) {
			until := snap.claudeResetUntil
			if until.IsZero() {
				until = snap.resetUntil
			}
			holdAgyModels(&st, agyClaudeModels, until, now, "agy Claude 3p quota unavailable")
		}
		logins[login] = st
	}
}

func holdAgyModels(st *reach.LoginState, ids []route.ModelID, until, now time.Time, reason string) {
	if st.Models == nil {
		st.Models = make(map[route.ModelID]reach.RouteState, len(ids))
	}
	hold := reach.RouteState{
		Healthy: false, StatusCode: 429, CooldownUntil: until.UTC(), UpdatedAt: now.UTC(), Reason: reason,
	}
	for _, id := range ids {
		st.Models[id] = hold
	}
}

func catalogGeminiModels(cat *models.Catalog) []reach.ServedModel {
	var out []reach.ServedModel
	if cat != nil {
		for _, id := range cat.IDs() {
			if meta, ok := cat.Lookup(id); ok && meta.Family == "gemini" {
				out = append(out, reach.ServedModel{
					ID: meta.ID, Served: meta.ID, Family: "gemini", Wire: route.WireGemini,
					Task: "llm/v1/chat", Ready: true,
				})
			}
		}
	}
	if len(out) == 0 {
		for _, id := range []route.ModelID{"gemini-4-argon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-4-neon", "gemini-3-8-flash"} {
			out = append(out, reach.ServedModel{ID: id, Served: id, Family: "gemini", Wire: route.WireGemini, Task: "llm/v1/chat", Ready: true})
		}
	}
	return out
}

// selectGeminiLaunch scopes bare `claude-code gemini` (and `--apikey`/`--oauth`/matching `--account`) to Google first.
func selectGeminiLaunch(ctx context.Context, lf launchFlags) (launchFlags, bool) {
	if lf.provider == "" && lf.profile == "" {
		if lf.apiKey || lf.oauth {
			lf.provider = route.ProviderGoogle
			return lf, true
		}
		if lf.account != "" && googleHasAccount(ctx, lf.vaultPath, lf.account) {
			lf.provider = route.ProviderGoogle
			return lf, true
		}
	}
	if selects(lf) {
		return lf, true
	}
	lf.provider, lf.ownLogin = route.ProviderGoogle, true
	return lf, true
}

func googleHasAccount(ctx context.Context, vaultPath, want string) bool {
	reg, err := launchRegistry(ctx, vaultPath)
	if err != nil {
		return false
	}
	for _, prof := range reg.Accounts(route.ProviderGoogle) {
		if !prof.Disabled && matchesAccount(prof, want) {
			return true
		}
	}
	return false
}

// widenGeminiLaunchOnGoogle steps from a held or deprecated pinned model to the other Google tier-table routes first.
func widenGeminiLaunchOnGoogle(ctx context.Context, lf launchFlags, rf ResolveFlags) (route.RoutePlan, bool) {
	if lf.model != "" || rf.Provider != string(route.ProviderGoogle) {
		return route.RoutePlan{}, false
	}
	gRF := rf
	if gRF.Tier == "" {
		gRF.Tier = string(route.TierFrontier)
	}
	gRF.Fallback = string(route.FallbackAgents)
	in, err := LoadPickInput(ctx, string(route.AgentGemini), gRF)
	if err != nil {
		return route.RoutePlan{}, false
	}
	plan, planErr := pick.Plan(in)
	if planErr != nil || len(plan.Hops) == 0 || plan.Hops[0].Route.Provider != route.ProviderGoogle {
		return route.RoutePlan{}, false
	}
	if reg, rerr := launchRegistry(ctx, lf.vaultPath); rerr == nil {
		StampRoutePlan(reg, &plan)
	}
	return plan, true
}

// stepDownDatabricksGeminiDefault clears default Argon when unverified on the profile so existing Gemini models run.
func stepDownDatabricksGeminiDefault(
	ctx context.Context, agent route.AgentID, lf *launchFlags, rf ResolveFlags, plan route.RoutePlan, planErr error,
) (route.RoutePlan, ResolveFlags, error) {
	if agent != route.AgentGemini || lf.provider != route.ProviderDatabricks || !lf.modelDefault ||
		lf.model != launch.DefaultDatabricksGeminiModel || (planErr == nil && len(plan.Hops) > 0) {
		return plan, rf, planErr
	}
	next := *lf
	next.model = ""
	nextRF := launchResolveFlags(agent, next)
	in, err := LoadPickInput(ctx, string(agent), nextRF)
	if err != nil {
		return plan, rf, planErr
	}
	nextPlan, nextErr := pick.Plan(in)
	if nextErr == nil && len(nextPlan.Hops) > 0 {
		*lf = next
		return nextPlan, nextRF, nil
	}
	return plan, rf, planErr
}

// widenGeminiLaunchToDatabricks prefers verified Databricks serving endpoints (Argon first) before AI Gateway failover.
func widenGeminiLaunchToDatabricks(ctx context.Context, lf launchFlags, rf ResolveFlags) (route.RoutePlan, bool) {
	if !lf.ownLogin || lf.profile != "" || lf.auth != "" || lf.account != "" {
		return route.RoutePlan{}, false
	}
	candidates := []string{rf.Model}
	if rf.Model == "" {
		candidates = []string{launch.DefaultDatabricksGeminiModel, ""}
	}
	for _, model := range candidates {
		dbxRF := rf
		dbxRF.Provider, dbxRF.Profile, dbxRF.Model = string(route.ProviderDatabricks), "", model
		in, err := LoadPickInput(ctx, string(route.AgentGemini), dbxRF)
		if err != nil {
			continue
		}
		plan, planErr := pick.Plan(in)
		if planErr != nil || len(plan.Hops) == 0 {
			continue
		}
		if reg, rerr := launchRegistry(ctx, lf.vaultPath); rerr == nil {
			StampRoutePlan(reg, &plan)
		}
		return plan, true
	}
	return route.RoutePlan{}, false
}

// widenGeminiLaunchToAIGateway is the final fallback to AI Gateway Gemini when no Google route is healthy.
func widenGeminiLaunchToAIGateway(ctx context.Context, lf launchFlags, rf ResolveFlags) (route.RoutePlan, bool) {
	if !lf.ownLogin || lf.profile != "" || lf.auth != "" || lf.account != "" {
		return route.RoutePlan{}, false
	}
	gwRF := rf
	gwRF.Provider, gwRF.Profile = string(route.ProviderAIGateway), ""
	in, err := LoadPickInput(ctx, string(route.AgentGemini), gwRF)
	if err != nil {
		return route.RoutePlan{}, false
	}
	plan, planErr := pick.Plan(in)
	if planErr != nil || len(plan.Hops) == 0 {
		return route.RoutePlan{}, false
	}
	if reg, rerr := launchRegistry(ctx, lf.vaultPath); rerr == nil {
		StampRoutePlan(reg, &plan)
	}
	return plan, true
}

// GoogleVSCodeChecks exposes configured Google API-key accounts as VS Code picker tabs via the loopback proxy.
func GoogleVSCodeChecks(ctx context.Context, store *vault.Store, reg *registry.Registry, cat *models.Catalog) []dbx.ProfileCheck {
	if reg == nil {
		return nil
	}
	spec, ok := reg.Provider(route.ProviderGoogle)
	if !ok || spec.Disabled {
		return nil
	}
	secrets, err := googleSecretNames(ctx, store)
	if err != nil {
		return nil
	}
	served := catalogGeminiModels(cat)
	host := cmp.Or(spec.Endpoint.BaseURL, spec.BaseURL, "https://generativelanguage.googleapis.com")
	now := time.Now().UTC()
	var out []dbx.ProfileCheck
	profiles := reg.Accounts(route.ProviderGoogle)
	slices.SortFunc(profiles, func(a, b registry.ProfileSpec) int { return strings.Compare(string(a.ID), string(b.ID)) })
	for _, prof := range profiles {
		kind := reach.AuthKind(cmp.Or(spec.EffectiveAuth(prof).Kind, string(prof.Auth)))
		if prof.Disabled || kind != reach.AuthKey || !hasStaticCredential(secrets, spec, prof) {
			continue
		}
		out = append(out, dbx.ProfileCheck{
			Profile: prof.ID, Login: route.ProviderGoogle.Login(prof.ID),
			Surface: route.SurfaceDirect, Host: host,
			Auth: reach.AuthKey, Health: reach.HealthOK, Models: served, CheckedAt: now,
			Account: reach.AccountBinding{
				Provider: route.ProviderGoogle, Profile: prof.ID, HostURL: host,
				Auth: reach.AccountAuth{Kind: reach.AuthKey, Health: reach.HealthOK, Identity: strings.TrimSpace(prof.Account)},
			},
		})
	}
	return out
}

func googleSecretNames(ctx context.Context, store *vault.Store) (map[string]bool, error) {
	if store != nil {
		names, err := store.ListSecrets()
		if err != nil {
			return nil, err
		}
		set := make(map[string]bool, len(names))
		for _, n := range names {
			set[n] = true
		}
		return set, nil
	}
	snap, err := loadOverlaySnapshot(ctx, "")
	if err != nil {
		return nil, err
	}
	return snap.secretNames, nil
}
