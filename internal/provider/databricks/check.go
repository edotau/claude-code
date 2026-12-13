package databricks

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// CheckSchemaVersion is the JSON schema version of CheckReport.
const CheckSchemaVersion = 1

const gatewayHostCachePrefix = "databricks:gateway:"

// AuthStatus describes the health of one credential lane (SP M2M or user OAuth) on a profile.
type AuthStatus struct {
	Configured bool              `json:"configured"`
	Health     reach.LoginHealth `json:"health"`
	Source     string            `json:"source,omitempty"`
	Identity   string            `json:"identity,omitempty"`
	ExpiresAt  time.Time         `json:"expires_at,omitzero"`
	Error      string            `json:"error,omitempty"`
}

// ProfileCheck holds the credential health, serving summary, and AI Gateway summary for one workspace profile.
type ProfileCheck struct {
	Account           reach.AccountBinding `json:"account"`
	Profile           route.ProfileID      `json:"profile"`
	Login             route.LoginID        `json:"login"`
	Surface           route.Surface        `json:"surface,omitempty"`
	Host              string               `json:"host,omitempty"`
	Auth              reach.AuthKind       `json:"auth"`
	Health            reach.LoginHealth    `json:"health"`
	SP                AuthStatus           `json:"sp"`
	UserOAuth         AuthStatus           `json:"user_oauth"`
	TotalEndpoints    int                  `json:"total_endpoints"`
	ReadyEndpoints    int                  `json:"ready_endpoints"`
	UpdatingEndpoints int                  `json:"updating_endpoints,omitempty"`
	GatewayEndpoints  int                  `json:"gateway_endpoints,omitempty"`
	GatewayReady      int                  `json:"gateway_ready,omitempty"`
	Models            []reach.ServedModel  `json:"models,omitempty"`
	GatewayModels     []reach.ServedModel  `json:"gateway_models,omitempty"`
	Cached            bool                 `json:"cached,omitempty"`
	CheckedAt         time.Time            `json:"checked_at"`
	Error             string               `json:"error,omitempty"`
}

// CheckReport wraps a slice of profile checks in a versioned JSON envelope.
type CheckReport struct {
	Schema    int            `json:"schema"`
	CheckedAt time.Time      `json:"checked_at"`
	Profiles  []ProfileCheck `json:"profiles"`
}

// DefaultCheckCacheTTL is how long a stored serving or gateway listing answers a check without a network call.
const DefaultCheckCacheTTL = 5 * time.Minute

// checkWorkers bounds how many workspace profiles CheckAllWith probes at once.
const checkWorkers = 4

// CheckOptions tunes one check run; the zero value reuses fresh listings and keeps any OAuth cooldown hold.
type CheckOptions struct {
	// ForceRefresh skips the listing cache and allows the one-shot OAuth cooldown retry.
	ForceRefresh bool
	// CacheTTL is the listing reuse window; zero selects DefaultCheckCacheTTL unless NoCache is set.
	CacheTTL time.Duration
	// NoCache always fetches listings live without clearing an OAuth cooldown hold.
	NoCache bool
	// CooldownRetry clears a cooling-down OAuth hold and tries one live refresh, as an explicit check asks.
	CooldownRetry bool
}

func (o CheckOptions) listingTTL() time.Duration {
	if o.ForceRefresh || o.NoCache {
		return 0
	}
	if o.CacheTTL > 0 {
		return o.CacheTTL
	}
	return DefaultCheckCacheTTL
}

// checker carries one check run's shared acquirer, listing cache, HTTP client and options.
type checker struct {
	acq    *auth.Acquirer
	cache  *inventory.ServedCache
	client *http.Client
	ttl    time.Duration
	retry  bool
}

type checkJob struct {
	prov registry.ProviderSpec
	prof registry.ProfileSpec
}

func newChecker(acq *auth.Acquirer, servedCache *inventory.ServedCache, opts CheckOptions) *checker {
	if acq == nil {
		acq = auth.NewAcquirer(nil, nil)
	}
	return &checker{
		acq:    acq,
		cache:  servedCache,
		client: workspaceHTTPClient(apiTimeout),
		ttl:    opts.listingTTL(),
		retry:  opts.ForceRefresh || opts.CooldownRetry,
	}
}

// CheckAll checks every configured Databricks workspace profile with CheckOptions{}.
func CheckAll(
	ctx context.Context,
	reg *registry.Registry,
	acq *auth.Acquirer,
	servedCache *inventory.ServedCache,
) ([]ProfileCheck, error) {
	return CheckAllWith(ctx, reg, acq, servedCache, CheckOptions{})
}

// CheckAllWith checks every workspace profile concurrently and caches ready serving and gateway listings.
func CheckAllWith(
	ctx context.Context,
	reg *registry.Registry,
	acq *auth.Acquirer,
	servedCache *inventory.ServedCache,
	opts CheckOptions,
) ([]ProfileCheck, error) {
	profiles, err := ResolveProfiles(reg)
	if err != nil {
		return nil, err
	}
	gwProfiles, err := ResolveGatewayProfiles(reg)
	if err != nil {
		return nil, err
	}
	jobs := make([]checkJob, 0, len(profiles)+len(gwProfiles))
	prov := databricksProvider(reg)
	for _, prof := range profiles {
		jobs = append(jobs, checkJob{prov: prov, prof: prof})
	}
	if len(gwProfiles) > 0 {
		gwProv := aiGatewayProvider(reg)
		for _, prof := range gwProfiles {
			jobs = append(jobs, checkJob{prov: gwProv, prof: prof})
		}
	}
	return newChecker(acq, servedCache, opts).all(ctx, jobs)
}

// all runs jobs on at most checkWorkers goroutines; each writes only its own slot, so order matches jobs.
func (c *checker) all(ctx context.Context, jobs []checkJob) ([]ProfileCheck, error) {
	out := make([]ProfileCheck, len(jobs))
	done := make([]bool, len(jobs))
	sem := make(chan struct{}, checkWorkers)
	var wg sync.WaitGroup
	for i, job := range jobs {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			out[i], done[i] = c.profile(ctx, job.prov, job.prof), true
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		finished := make([]ProfileCheck, 0, len(out))
		for i := range out {
			if done[i] {
				finished = append(finished, out[i])
			}
		}
		return finished, err
	}
	return out, nil
}

// CheckProfile checks one workspace profile; an explicit single check retries a cooling-down OAuth hold once.
func CheckProfile(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	acq *auth.Acquirer,
	servedCache *inventory.ServedCache,
) ProfileCheck {
	return CheckProfileWith(ctx, prov, prof, acq, servedCache, CheckOptions{CooldownRetry: true})
}

// CheckProfileWith probes SP M2M, user OAuth, serving endpoints, and AI Gateway models for one workspace profile.
func CheckProfileWith(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	acq *auth.Acquirer,
	servedCache *inventory.ServedCache,
	opts CheckOptions,
) ProfileCheck {
	return newChecker(acq, servedCache, opts).profile(ctx, prov, prof)
}

func (c *checker) profile(ctx context.Context, prov registry.ProviderSpec, prof registry.ProfileSpec) ProfileCheck {
	now := time.Now().UTC()
	host := WorkspaceHost(prof, auth.DBXSection{})
	res := ProfileCheck{
		Profile:   prof.ID,
		Login:     prof.Login(),
		Surface:   prof.Surface,
		Host:      host,
		Auth:      prof.Auth,
		Health:    reach.HealthUnknown,
		CheckedAt: now,
	}
	var spTok auth.Token
	var spStatus AuthStatus
	var wg sync.WaitGroup
	wg.Go(func() { spTok, spStatus = c.probe(ctx, prov, prof, reach.AuthM2M) })
	oauthTok, oauthStatus := c.probe(ctx, prov, prof, reach.AuthOAuth)
	wg.Wait()
	if prof.Auth == reach.AuthOAuth && host != "" &&
		oauthStatus.Health == reach.HealthUnconfigured && spStatus.Health != reach.HealthOK {
		// An oauth workspace with no healthy SP and no stored sign-in needs an interactive login.
		oauthStatus = AuthStatus{Configured: true, Health: reach.HealthNeedsLogin, Error: auth.ErrNeedsLogin.Error()}
	}
	res.SP = spStatus
	res.UserOAuth = oauthStatus

	bearer, activeKind, activeStatus := c.selectBearer(ctx, prov, prof, spTok, spStatus, oauthTok, oauthStatus)
	res.Health = activeStatus.Health
	res.Account = buildAccountBinding(prov, prof, host, activeKind, activeStatus)
	if bearer == "" {
		res.Error = activeStatus.Error
		applyCachedModels(&res, prof, c.cache, now)
		return res
	}
	altBearer := spTok.Value
	if bearer == spTok.Value {
		altBearer = oauthTok.Value
	}
	c.models(&res, ctx, prov, prof, host, bearer, altBearer, now)
	return res
}

func buildAccountBinding(
	prov registry.ProviderSpec, prof registry.ProfileSpec, host string, kind reach.AuthKind, st AuthStatus,
) reach.AccountBinding {
	return reach.AccountBinding{
		Provider: cmp.Or(prof.Provider, prov.ID, route.ProviderDatabricks),
		Profile:  prof.ID,
		HostURL:  host,
		Auth: reach.AccountAuth{
			Kind:      cmp.Or(kind, prof.Auth),
			Health:    st.Health,
			Source:    st.Source,
			Identity:  st.Identity,
			ExpiresAt: st.ExpiresAt,
			Error:     st.Error,
		},
	}
}

// models fills listings; serving and workspace gateway run concurrently on copies so neither writes res directly.
func (c *checker) models(
	res *ProfileCheck, ctx context.Context, prov registry.ProviderSpec, prof registry.ProfileSpec,
	host, bearer, altBearer string, now time.Time,
) {
	if prov.EffectiveSurface(prof) == route.SurfaceGateway {
		c.populateGateway(res, ctx, prov, prof, host, bearer, now)
		return
	}
	served, gw := *res, *res
	var wg sync.WaitGroup
	wg.Go(func() { c.populateServing(&served, ctx, prov, host, bearer, now) })
	c.populateWorkspaceGateway(&gw, ctx, prof, host, bearer, altBearer, now)
	wg.Wait()
	*res = served
	if gw.GatewayModels != nil {
		res.GatewayModels, res.GatewayEndpoints, res.GatewayReady = gw.GatewayModels, gw.GatewayEndpoints, gw.GatewayReady
	}
	res.Cached = served.Cached
}

func (c *checker) probe(
	ctx context.Context, prov registry.ProviderSpec, prof registry.ProfileSpec, kind reach.AuthKind,
) (auth.Token, AuthStatus) {
	tok, err := c.acq.AcquireForAuth(ctx, prov, prof, kind)
	if c.retry && err != nil && kind == reach.AuthOAuth && strings.Contains(err.Error(), "cooling down") {
		// One-shot refresh only on an explicit check: a routine run keeps the hold so /oidc/v1/token is not spammed.
		_ = c.acq.ForgetOAuth(ctx, prof)
		tok, err = c.acq.AcquireForAuth(ctx, prov, prof, kind)
	}
	if err == nil && tok.Value != "" {
		return tok, AuthStatus{
			Configured: true,
			Health:     reach.HealthOK,
			Source:     tok.Source,
			Identity:   tok.Identity,
			ExpiresAt:  tok.ExpiresAt,
		}
	}
	return auth.Token{}, classifyAuthError(err)
}

func classifyAuthError(err error) AuthStatus {
	if err == nil || errors.Is(err, auth.ErrNoCredential) {
		return AuthStatus{Configured: false, Health: reach.HealthUnconfigured}
	}
	if errors.Is(err, auth.ErrNeedsLogin) {
		return AuthStatus{
			Configured: true,
			Health:     reach.HealthNeedsLogin,
			Error:      auth.ErrNeedsLogin.Error(),
		}
	}
	return AuthStatus{
		Configured: true,
		Health:     reach.HealthError,
		Error:      checkError(err),
	}
}

// Reports expose only typed status labels because arbitrary acquisition errors can contain credential-bearing URLs.
func checkError(err error) string {
	if tokenErr, ok := errors.AsType[*auth.TokenEndpointError](err); ok {
		return tokenErr.Error()
	}
	if reachErr, ok := errors.AsType[*inventory.ReachError](err); ok && reachErr.StatusCode != 0 {
		return fmt.Sprintf("serving endpoints: HTTP %d %s", reachErr.StatusCode, http.StatusText(reachErr.StatusCode))
	}
	if errors.Is(err, context.Canceled) {
		return "check canceled"
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return "check timed out"
	}
	return "credential or serving endpoint check failed"
}

func (c *checker) selectBearer(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	spTok auth.Token,
	spStatus AuthStatus,
	oauthTok auth.Token,
	oauthStatus AuthStatus,
) (string, reach.AuthKind, AuthStatus) {
	if prof.Auth == reach.AuthOAuth {
		if oauthTok.Value != "" {
			return oauthTok.Value, reach.AuthOAuth, oauthStatus
		}
		if prov.EffectiveSurface(prof) == route.SurfaceGateway && spTok.Value == "" {
			return "", reach.AuthOAuth, oauthStatus
		}
	}
	if spTok.Value != "" {
		return spTok.Value, reach.AuthM2M, spStatus
	}
	if oauthTok.Value != "" {
		return oauthTok.Value, reach.AuthOAuth, oauthStatus
	}
	if prof.Auth != "" && prof.Auth != reach.AuthM2M && prof.Auth != reach.AuthOAuth {
		tok, st := c.probe(ctx, prov, prof, prof.Auth)
		return tok.Value, prof.Auth, st
	}
	if prof.AuthSpec.PAT != nil && !prof.AuthSpec.PAT.Disabled && prof.AuthSpec.PAT.SecretRef != "" {
		if tok, st := c.probe(ctx, prov, prof, reach.AuthPAT); tok.Value != "" {
			return tok.Value, reach.AuthPAT, st
		}
	}
	if prof.Auth == reach.AuthOAuth {
		return "", reach.AuthOAuth, oauthStatus
	}
	return "", reach.AuthM2M, spStatus
}

func (c *checker) populateServing(
	res *ProfileCheck, ctx context.Context, prov registry.ProviderSpec, host, bearer string, now time.Time,
) {
	if host == "" {
		res.Health = reach.HealthUnconfigured
		res.Error = "missing workspace host"
		return
	}
	cached, fresh := c.freshListing(string(res.Login), host, now)
	models, err := cached, error(nil)
	if !fresh {
		models, err = inventory.FetchDatabricksServing(ctx, c.client, host, bearer)
	}
	if err != nil {
		res.Health = reach.HealthError
		res.Error = checkError(err)
		applyCachedModels(res, registry.ProfileSpec{ID: res.Profile}, c.cache, now)
		return
	}
	for i := range models {
		raw := cmp.Or(models[i].Served, models[i].ID)
		models[i].Served = raw
		models[i].ID = registry.CatalogModel(prov, raw)
	}
	res.Health = reach.HealthOK
	res.Models = models
	res.Cached = fresh
	res.TotalEndpoints, res.ReadyEndpoints, res.UpdatingEndpoints = countServingModels(models)
	if c.cache != nil && !fresh {
		_ = c.cache.PutHost(string(res.Login), host, models, now)
	}
}

// freshListing returns a non-empty listing stored under key for host and younger than the run's TTL.
func (c *checker) freshListing(key, host string, now time.Time) ([]reach.ServedModel, bool) {
	if c.ttl <= 0 || c.cache == nil {
		return nil, false
	}
	entry, ok := c.cache.Entry(key)
	if !ok || len(entry.Models) == 0 || (entry.Host != "" && entry.Host != host) {
		return nil, false
	}
	if age := now.Sub(entry.FetchedAt); age < 0 || age >= c.ttl {
		return nil, false
	}
	return entry.Models, true
}

func (c *checker) populateWorkspaceGateway(
	res *ProfileCheck, ctx context.Context, prof registry.ProfileSpec, host, bearer, altBearer string, now time.Time,
) {
	if host == "" {
		return
	}
	gwProv := aiGatewayProvider(nil)
	listed, fresh := c.freshListing(gatewayHostCachePrefix+host, host, now)
	if !fresh {
		var err error
		if listed, err = c.fetchGateway(ctx, host, bearer, altBearer); err != nil {
			applyCachedGatewayModels(res, gwProv, prof, host, c.cache, now)
			return
		}
		if c.cache != nil {
			_ = c.cache.PutHost(gatewayHostCachePrefix+host, host, listed, now)
		}
	}
	res.Cached = res.Cached || fresh
	gwModels := selectGatewayModels(gwProv, prof, listed)
	res.GatewayModels = gwModels
	res.GatewayEndpoints, res.GatewayReady, _ = countServingModels(gwModels)
}

// fetchGateway lists AI Gateway models with bearer, retrying once with the other lane's token.
func (c *checker) fetchGateway(ctx context.Context, host, bearer, altBearer string) ([]reach.ServedModel, error) {
	listed, err := inventory.FetchDatabricksGateway(ctx, c.client, host, bearer)
	if err != nil && altBearer != "" && altBearer != bearer {
		listed, err = inventory.FetchDatabricksGateway(ctx, c.client, host, altBearer)
	}
	return listed, err
}

func (c *checker) populateGateway(
	res *ProfileCheck, ctx context.Context, prov registry.ProviderSpec, prof registry.ProfileSpec,
	host, bearer string, now time.Time,
) {
	if host == "" {
		res.Health = reach.HealthUnconfigured
		res.Error = "missing workspace host"
		return
	}
	listed, fresh := c.freshListing(gatewayHostCachePrefix+host, host, now)
	if !fresh {
		var err error
		if listed, err = inventory.FetchDatabricksGateway(ctx, c.client, host, bearer); err != nil {
			res.Health = reach.HealthError
			res.Error = checkError(err)
			applyCachedModels(res, prof, c.cache, now)
			return
		}
	}
	models := selectGatewayModels(prov, prof, listed)
	res.Health = reach.HealthOK
	res.Models = models
	res.GatewayModels = models
	res.TotalEndpoints, res.ReadyEndpoints, _ = countServingModels(models)
	res.GatewayEndpoints, res.GatewayReady = res.TotalEndpoints, res.ReadyEndpoints
	res.Cached = fresh
	if c.cache != nil && !fresh {
		_ = c.cache.PutHost(string(res.Login), host, models, now)
		_ = c.cache.PutHost(gatewayHostCachePrefix+host, host, listed, now)
	}
}

func selectGatewayModels(
	prov registry.ProviderSpec, prof registry.ProfileSpec, listed []reach.ServedModel,
) []reach.ServedModel {
	if len(prof.Models) == 0 {
		out := slices.Clone(listed)
		for i := range out {
			out[i].Served = cmp.Or(out[i].Served, registry.ServedModelFor(prov, prof, out[i].ID))
			out[i].Ready = true
			out[i].State = cmp.Or(out[i].State, "READY")
		}
		return out
	}
	byID := make(map[route.ModelID]reach.ServedModel, len(listed))
	for _, m := range listed {
		byID[m.ID] = m
	}
	out := make([]reach.ServedModel, 0, len(prof.Models))
	for _, raw := range prof.Models {
		id := route.ModelID(strings.TrimPrefix(strings.TrimSpace(raw), "system.ai."))
		if id == "" {
			continue
		}
		if m, ok := byID[id]; ok {
			m.Served = registry.ServedModelFor(prov, prof, id)
			m.Ready, m.State = true, "READY"
			out = append(out, m)
			continue
		}
		out = append(out, reach.ServedModel{
			ID:     id,
			Served: registry.ServedModelFor(prov, prof, id),
			Task:   "llm/v1/chat",
			Ready:  false,
			State:  "UNLISTED",
		})
	}
	return out
}

func applyCachedModels(
	res *ProfileCheck, prof registry.ProfileSpec, servedCache *inventory.ServedCache, now time.Time,
) {
	if servedCache == nil {
		return
	}
	models, found, _ := servedCache.Get(string(res.Login), now)
	if !found && res.Host != "" {
		models, found, _ = servedCache.Get(res.Host, now)
	}
	if found {
		res.Models = models
		res.Cached = true
		res.TotalEndpoints, res.ReadyEndpoints, res.UpdatingEndpoints = countServingModels(models)
	}
	if res.Host != "" && res.Surface != route.SurfaceGateway {
		applyCachedGatewayModels(res, aiGatewayProvider(nil), prof, res.Host, servedCache, now)
	}
}

func applyCachedGatewayModels(
	res *ProfileCheck,
	gwProv registry.ProviderSpec,
	prof registry.ProfileSpec,
	host string,
	servedCache *inventory.ServedCache,
	now time.Time,
) {
	if servedCache == nil || host == "" {
		return
	}
	listed, found, _ := servedCache.Get(gatewayHostCachePrefix+host, now)
	if !found || len(listed) == 0 {
		return
	}
	gwModels := selectGatewayModels(gwProv, prof, listed)
	res.GatewayModels = gwModels
	res.GatewayEndpoints, res.GatewayReady, _ = countServingModels(gwModels)
}

func countServingModels(models []reach.ServedModel) (total, ready, updating int) {
	for _, m := range models {
		total++
		if m.Ready {
			ready++
		}
		upper := strings.ToUpper(strings.TrimSpace(m.State))
		if strings.Contains(upper, "IN_PROGRESS") || strings.Contains(upper, "UPDATING") {
			if upper != "NOT_UPDATING" {
				updating++
			}
		}
	}
	return total, ready, updating
}

// FormatCheckTable renders checks as a clean <=80-column table via platform/ansi.
func FormatCheckTable(checks []ProfileCheck) string {
	return FormatCheckTableWithTheme(checks, ansi.DefaultTheme())
}

// FormatCheckTableWithTheme renders checks as an <=80-column table using theme.
func FormatCheckTableWithTheme(checks []ProfileCheck, theme ansi.Theme) string {
	rows := make([][]string, 0, len(checks))
	for _, c := range checks {
		rows = append(rows, []string{
			string(c.Profile),
			shortHost(c.Host),
			formatAuthCell(c.SP, false, theme),
			formatAuthCell(c.UserOAuth, c.SP.Health == reach.HealthOK, theme),
			formatServingCell(c),
			formatGatewayCell(c),
			formatHealthCell(c.Health, theme),
		})
	}
	tbl := ansi.Table{
		Columns:  []string{"PROFILE", "HOST", "SP", "OAUTH", "SERVING", "GATEWAY", "STATUS"},
		Rows:     rows,
		MaxWidth: 80,
		Keep:     []int{0},
		Theme:    theme,
	}
	return tbl.Render() + signInHints(checks)
}

// signInHints prints one deduplicated sign-in command per workspace whose OAuth login needs renewal.
func signInHints(checks []ProfileCheck) string {
	var b strings.Builder
	seen := make(map[route.ProfileID]bool)
	for _, c := range checks {
		needs := c.Health == reach.HealthNeedsLogin ||
			(c.Auth == reach.AuthOAuth && c.UserOAuth.Health == reach.HealthNeedsLogin)
		if !needs {
			continue
		}
		target := c.Profile
		if src, ok := registry.AIGatewaySourceProfile(target); ok {
			target = src
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		fmt.Fprintf(&b, "sign in: claude-code databricks login --profile %s\n", target)
	}
	if len(seen) > 1 {
		b.WriteString("sign in all: claude-code databricks login\n")
	}
	return b.String()
}

// FormatCheckJSON encodes checks in a versioned JSON document (schema: 1).
func FormatCheckJSON(checks []ProfileCheck) ([]byte, error) {
	doc := CheckReport{
		Schema:    CheckSchemaVersion,
		CheckedAt: time.Now().UTC(),
		Profiles:  checks,
	}
	if doc.Profiles == nil {
		doc.Profiles = []ProfileCheck{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("databricks: marshal check report: %w", err)
	}
	return append(data, '\n'), nil
}

func shortHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimRight(host, "/")
	if host == "" {
		return "-"
	}
	return host
}

func formatAuthCell(st AuthStatus, spHealthy bool, theme ansi.Theme) string {
	switch st.Health {
	case reach.HealthOK:
		return theme.OK("ok")
	case reach.HealthNeedsLogin:
		if spHealthy {
			return theme.Dim("idle")
		}
		return theme.Warn("login")
	case reach.HealthExpired:
		return theme.Warn("exp")
	case reach.HealthError:
		return theme.Err("err")
	default:
		if spHealthy {
			return theme.Dim("idle")
		}
		return theme.Dim("none")
	}
}

func formatServingCell(c ProfileCheck) string {
	if c.Surface == route.SurfaceGateway {
		return "-"
	}
	if c.TotalEndpoints == 0 && c.ReadyEndpoints == 0 && c.Health != reach.HealthOK && !c.Cached {
		return "-"
	}
	cell := fmt.Sprintf("%d/%d", c.ReadyEndpoints, c.TotalEndpoints)
	if c.UpdatingEndpoints > 0 {
		cell = fmt.Sprintf("%s (~%d)", cell, c.UpdatingEndpoints)
	}
	if c.Cached {
		cell += "*"
	}
	return cell
}

func formatGatewayCell(c ProfileCheck) string {
	if c.GatewayEndpoints > 0 || c.GatewayReady > 0 {
		return fmt.Sprintf("%d/%d", c.GatewayReady, c.GatewayEndpoints)
	}
	if c.Surface == route.SurfaceGateway && (c.TotalEndpoints > 0 || c.Health == reach.HealthOK) {
		return fmt.Sprintf("%d/%d", c.ReadyEndpoints, c.TotalEndpoints)
	}
	return "-"
}

func formatHealthCell(h reach.LoginHealth, theme ansi.Theme) string {
	switch h {
	case reach.HealthOK:
		return theme.OK(string(h))
	case reach.HealthNeedsLogin:
		return theme.Warn("sign in")
	case reach.HealthExpired, reach.HealthUnconfigured:
		return theme.Warn(string(h))
	case reach.HealthError:
		return theme.Err(string(h))
	default:
		return theme.Dim(string(h))
	}
}
