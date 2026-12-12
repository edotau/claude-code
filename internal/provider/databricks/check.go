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

// AuthStatus describes the health of one credential lane (SP M2M or user OAuth) on a profile.
type AuthStatus struct {
	Configured bool              `json:"configured"`
	Health     reach.LoginHealth `json:"health"`
	Source     string            `json:"source,omitempty"`
	Identity   string            `json:"identity,omitempty"`
	ExpiresAt  time.Time         `json:"expires_at,omitzero"`
	Error      string            `json:"error,omitempty"`
}

// ProfileCheck holds the credential health and serving-endpoint summary for one Databricks profile.
type ProfileCheck struct {
	Account        reach.AccountBinding `json:"account"`
	Profile        route.ProfileID      `json:"profile"`
	Login          route.LoginID        `json:"login"`
	Surface        route.Surface        `json:"surface,omitempty"`
	Host           string               `json:"host,omitempty"`
	Auth           reach.AuthKind       `json:"auth"`
	Health         reach.LoginHealth    `json:"health"`
	SP             AuthStatus           `json:"sp"`
	UserOAuth      AuthStatus           `json:"user_oauth"`
	TotalEndpoints int                  `json:"total_endpoints"`
	ReadyEndpoints int                  `json:"ready_endpoints"`
	Models         []reach.ServedModel  `json:"models,omitempty"`
	Cached         bool                 `json:"cached,omitempty"`
	CheckedAt      time.Time            `json:"checked_at"`
	Error          string               `json:"error,omitempty"`
}

// CheckReport wraps a slice of profile checks in a versioned JSON envelope.
type CheckReport struct {
	Schema    int            `json:"schema"`
	CheckedAt time.Time      `json:"checked_at"`
	Profiles  []ProfileCheck `json:"profiles"`
}

// CheckAll checks every configured Databricks serving and AI Gateway profile and caches ready endpoints.
func CheckAll(
	ctx context.Context,
	reg *registry.Registry,
	acq *auth.Acquirer,
	servedCache *inventory.ServedCache,
) ([]ProfileCheck, error) {
	if acq == nil {
		acq = auth.NewAcquirer(nil, nil)
	}
	prov := databricksProvider(reg)
	profiles, err := ResolveProfiles(reg)
	if err != nil {
		return nil, err
	}
	gwProfiles, err := ResolveGatewayProfiles(reg)
	if err != nil {
		return nil, err
	}
	out := make([]ProfileCheck, 0, len(profiles)+len(gwProfiles))
	for _, prof := range profiles {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out = append(out, CheckProfile(ctx, prov, prof, acq, servedCache))
	}
	gwProv := aiGatewayProvider(reg)
	for _, prof := range gwProfiles {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out = append(out, CheckProfile(ctx, gwProv, prof, acq, servedCache))
	}
	return out, nil
}

// CheckProfile probes SP M2M, optional user OAuth, and serving endpoints for one Databricks profile.
func CheckProfile(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	acq *auth.Acquirer,
	servedCache *inventory.ServedCache,
) ProfileCheck {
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
	spTok, spStatus := probeAuthKind(ctx, acq, prov, prof, reach.AuthM2M)
	oauthTok, oauthStatus := probeAuthKind(ctx, acq, prov, prof, reach.AuthOAuth)
	if prof.Auth == reach.AuthOAuth && host != "" && oauthStatus.Health == reach.HealthUnconfigured {
		// An oauth profile with a host and no stored sign-in needs a sign-in, not configuration.
		oauthStatus = AuthStatus{Configured: true, Health: reach.HealthNeedsLogin, Error: auth.ErrNeedsLogin.Error()}
	}
	res.SP = spStatus
	res.UserOAuth = oauthStatus

	bearer, activeStatus := selectBearer(ctx, acq, prov, prof, spTok, spStatus, oauthTok, oauthStatus)
	res.Health = activeStatus.Health
	res.Account = reach.AccountBinding{
		Provider: route.ProviderDatabricks,
		Profile:  prof.ID,
		HostURL:  host,
		Auth: reach.AccountAuth{
			Kind:      prof.Auth,
			Health:    activeStatus.Health,
			Source:    activeStatus.Source,
			Identity:  activeStatus.Identity,
			ExpiresAt: activeStatus.ExpiresAt,
			Error:     activeStatus.Error,
		},
	}
	if bearer == "" {
		res.Error = activeStatus.Error
		applyCachedModels(&res, servedCache, now)
		return res
	}
	populateProfileModels(&res, ctx, prov, prof, host, bearer, servedCache, now)
	return res
}

func populateProfileModels(
	res *ProfileCheck, ctx context.Context, prov registry.ProviderSpec, prof registry.ProfileSpec,
	host, bearer string, servedCache *inventory.ServedCache, now time.Time,
) {
	if prov.EffectiveSurface(prof) == route.SurfaceGateway {
		populateGateway(res, ctx, prov, prof, host, bearer, servedCache, now)
		return
	}
	populateServing(res, ctx, prov, host, bearer, servedCache, now)
}

func probeAuthKind(
	ctx context.Context,
	acq *auth.Acquirer,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	kind reach.AuthKind,
) (auth.Token, AuthStatus) {
	probe := prof.Clone()
	probe.Auth = kind
	tok, err := acq.AcquireExact(ctx, prov, probe)
	if err != nil && kind == reach.AuthOAuth && strings.Contains(err.Error(), "cooling down") {
		// One-shot preflight refresh fallback: clear a cached sign-in hold and try one live refresh before giving up.
		_ = acq.ForgetOAuth(ctx, probe)
		tok, err = acq.AcquireExact(ctx, prov, probe)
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

func selectBearer(
	ctx context.Context,
	acq *auth.Acquirer,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	spTok auth.Token,
	spStatus AuthStatus,
	oauthTok auth.Token,
	oauthStatus AuthStatus,
) (string, AuthStatus) {
	if prof.Auth == reach.AuthOAuth {
		if oauthTok.Value != "" {
			return oauthTok.Value, oauthStatus
		}
		if prov.EffectiveSurface(prof) == route.SurfaceGateway {
			return "", oauthStatus
		}
	}
	if spTok.Value != "" {
		return spTok.Value, spStatus
	}
	if oauthTok.Value != "" {
		return oauthTok.Value, oauthStatus
	}
	if prof.Auth != reach.AuthM2M && prof.Auth != reach.AuthOAuth {
		tok, st := probeAuthKind(ctx, acq, prov, prof, prof.Auth)
		if tok.Value != "" {
			return tok.Value, st
		}
		return "", st
	}
	if prof.Auth == reach.AuthOAuth {
		return "", oauthStatus
	}
	return "", spStatus
}

func populateServing(
	res *ProfileCheck,
	ctx context.Context,
	prov registry.ProviderSpec,
	host, bearer string,
	servedCache *inventory.ServedCache,
	now time.Time,
) {
	if host == "" {
		res.Health = reach.HealthUnconfigured
		res.Error = "missing workspace host"
		return
	}
	models, err := inventory.FetchDatabricksServing(ctx, nil, host, bearer)
	if err != nil {
		res.Health = reach.HealthError
		res.Error = checkError(err)
		applyCachedModels(res, servedCache, now)
		return
	}
	for i := range models {
		raw := cmp.Or(models[i].Served, models[i].ID)
		models[i].Served = raw
		models[i].ID = registry.CatalogModel(prov, raw)
	}
	res.Health = reach.HealthOK
	res.Models = models
	res.TotalEndpoints, res.ReadyEndpoints = countReadyModels(models)
	if servedCache != nil {
		_ = servedCache.PutHost(string(res.Login), host, models, now)
	}
}

func populateGateway(
	res *ProfileCheck,
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	host, bearer string,
	servedCache *inventory.ServedCache,
	now time.Time,
) {
	if host == "" {
		res.Health = reach.HealthUnconfigured
		res.Error = "missing workspace host"
		return
	}
	listed, err := inventory.FetchDatabricksGateway(ctx, nil, host, bearer)
	if err != nil {
		res.Health = reach.HealthError
		res.Error = checkError(err)
		applyCachedModels(res, servedCache, now)
		return
	}
	models := selectGatewayModels(prov, prof, listed)
	res.Health = reach.HealthOK
	res.Models = models
	res.TotalEndpoints, res.ReadyEndpoints = countReadyModels(models)
	if servedCache != nil {
		_ = servedCache.PutHost(string(res.Login), host, models, now)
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

func applyCachedModels(res *ProfileCheck, servedCache *inventory.ServedCache, now time.Time) {
	if servedCache == nil {
		return
	}
	models, found, _ := servedCache.Get(string(res.Login), now)
	if !found && res.Host != "" {
		models, found, _ = servedCache.Get(res.Host, now)
	}
	if !found {
		return
	}
	res.Models = models
	res.Cached = true
	res.TotalEndpoints, res.ReadyEndpoints = countReadyModels(models)
}

func countReadyModels(models []reach.ServedModel) (total, ready int) {
	for _, m := range models {
		total++
		if m.Ready {
			ready++
		}
	}
	return total, ready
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
			formatAuthCell(c.SP, theme),
			formatAuthCell(c.UserOAuth, theme),
			formatReadyCell(c),
			formatHealthCell(c.Health, theme),
		})
	}
	tbl := ansi.Table{
		Columns:  []string{"PROFILE", "HOST", "SP", "OAUTH", "READY", "STATUS"},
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

func formatAuthCell(st AuthStatus, theme ansi.Theme) string {
	switch st.Health {
	case reach.HealthOK:
		return theme.OK("ok")
	case reach.HealthNeedsLogin:
		return theme.Warn("login")
	case reach.HealthExpired:
		return theme.Warn("exp")
	case reach.HealthError:
		return theme.Err("err")
	default:
		return theme.Dim("none")
	}
}

func formatReadyCell(c ProfileCheck) string {
	if c.TotalEndpoints == 0 && c.ReadyEndpoints == 0 && c.Health != reach.HealthOK && !c.Cached {
		return "-"
	}
	cell := fmt.Sprintf("%d/%d", c.ReadyEndpoints, c.TotalEndpoints)
	if c.Cached {
		cell += "*"
	}
	return cell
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
