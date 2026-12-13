package databricks

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// LoginSchemaVersion is the JSON schema version of LoginResult.
const LoginSchemaVersion = 1

// LoginProgress describes a live per-workspace milestone during LoginAll.
type LoginProgress struct {
	Index   int
	Total   int
	Profile route.ProfileID
	Stage   string // "start" | "browser" | "ok" | "failed"
	Err     error
}

// LoginOpts configures a Databricks U2M OAuth + M2M credential sign-in run.
type LoginOpts struct {
	Profile   string
	User      bool
	NoBrowser bool
	Port      int
	// Paste, when set, is read for the redirected URL or code beside the callback listener.
	Paste      io.Reader
	OpenURL    func(authURL string) error
	OnProgress func(LoginProgress)
}

// LoginResult reports the outcome of a workspace U2M + optional M2M login without exposing secret values.
type LoginResult struct {
	Schema         int             `json:"schema"`
	Profile        route.ProfileID `json:"profile"`
	Login          route.LoginID   `json:"login"`
	Host           string          `json:"host"`
	Auth           reach.AuthKind  `json:"auth"`
	Identity       string          `json:"identity"`
	Source         string          `json:"source"`
	ExpiresAt      time.Time       `json:"expires_at,omitzero"`
	Fingerprint    string          `json:"fingerprint,omitempty"`
	AuthURL        string          `json:"auth_url,omitempty"`
	M2MProfile     route.ProfileID `json:"m2m_profile,omitempty"`
	M2MStatus      string          `json:"m2m_status,omitempty"`
	M2MExpiresAt   time.Time       `json:"m2m_expires_at,omitzero"`
	M2MFingerprint string          `json:"m2m_fingerprint,omitempty"`
	Error          string          `json:"error,omitempty"`
}

type workspaceGroup struct {
	host     string
	primary  registry.ProfileSpec
	profiles []registry.ProfileSpec
}

// Login signs in one profile, preferring headless M2M unless User explicitly requests U2M.
func Login(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, opts LoginOpts,
) (LoginResult, error) {
	results, err := LoginAll(ctx, reg, acq, opts)
	if err != nil {
		return LoginResult{}, err
	}
	return results[0], nil
}

// LoginAll signs in the requested --profile, or every configured workspace host when opts.Profile is empty.
func LoginAll(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, opts LoginOpts,
) ([]LoginResult, error) {
	if acq == nil {
		return nil, errors.New("databricks: login requires a non-nil auth acquirer")
	}
	groups, prov, err := resolveLoginGroups(reg, strings.TrimSpace(opts.Profile))
	if err != nil {
		return nil, err
	}
	out := make([]LoginResult, 0, len(groups))
	var errs []error
	for i, g := range groups {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		profID := pickU2MTarget(g).ID
		emitLoginProgress(opts.OnProgress, i+1, len(groups), profID, "start", nil)
		res, err := loginWorkspace(ctx, reg, prov, g, acq, stepLoginOpts(opts, i+1, len(groups), profID))
		if err != nil {
			res.Error = checkError(err)
			out = append(out, res)
			errs = append(errs, fmt.Errorf("%s: %w", profID, err))
			emitLoginProgress(opts.OnProgress, i+1, len(groups), profID, "failed", err)
			continue
		}
		out = append(out, res)
		emitLoginProgress(opts.OnProgress, i+1, len(groups), profID, "ok", nil)
	}
	return out, errors.Join(errs...)
}

func stepLoginOpts(opts LoginOpts, idx, total int, prof route.ProfileID) LoginOpts {
	if opts.OnProgress == nil {
		return opts
	}
	step := opts
	step.OpenURL = func(authURL string) error {
		if opts.OpenURL != nil {
			if err := opts.OpenURL(authURL); err != nil {
				return err
			}
		}
		if opts.Paste == nil {
			emitLoginProgress(opts.OnProgress, idx, total, prof, "browser", nil)
		}
		return nil
	}
	return step
}

func emitLoginProgress(fn func(LoginProgress), idx, total int, prof route.ProfileID, stage string, err error) {
	if fn != nil {
		fn(LoginProgress{Index: idx, Total: total, Profile: prof, Stage: stage, Err: err})
	}
}

func resolveLoginGroups(
	reg *registry.Registry, rawProfile string,
) ([]workspaceGroup, registry.ProviderSpec, error) {
	dbxProv := databricksProvider(reg)
	allProfiles, err := ResolveProfiles(reg)
	if err != nil {
		return nil, registry.ProviderSpec{}, err
	}
	id := route.ProfileID(rawProfile)
	if src, ok := registry.AIGatewaySourceProfile(id); ok {
		id = src
	}
	if id != "" {
		_, prof, err := ResolveProfile(reg, id)
		if err != nil {
			return nil, registry.ProviderSpec{}, err
		}
		host := WorkspaceHost(prof, auth.DBXSection{})
		if host == "" {
			return nil, registry.ProviderSpec{}, fmt.Errorf("databricks: %s: workspace host is not configured", prof.Login())
		}
		return []workspaceGroup{{
			host:     host,
			primary:  withHost(prof, host),
			profiles: siblingsForHost(allProfiles, prof, host),
		}}, dbxProv, nil
	}
	if len(allProfiles) == 0 {
		return nil, registry.ProviderSpec{}, missingProfileError(nil)
	}
	groups := groupWorkspacesByHost(allProfiles)
	if len(groups) == 0 {
		return nil, registry.ProviderSpec{}, errors.New("databricks: no profiles have a workspace host configured")
	}
	return groups, dbxProv, nil
}

func groupWorkspacesByHost(profiles []registry.ProfileSpec) []workspaceGroup {
	byHost := make(map[string]int)
	var groups []workspaceGroup
	for _, prof := range profiles {
		host := WorkspaceHost(prof, auth.DBXSection{})
		if host == "" {
			continue
		}
		p := withHost(prof, host)
		idx, ok := byHost[host]
		if !ok {
			byHost[host] = len(groups)
			groups = append(groups, workspaceGroup{host: host, primary: p, profiles: []registry.ProfileSpec{p}})
			continue
		}
		groups[idx].profiles = append(groups[idx].profiles, p)
		if groups[idx].primary.Auth != reach.AuthOAuth && p.Auth == reach.AuthOAuth {
			groups[idx].primary = p
		}
	}
	return groups
}

func siblingsForHost(all []registry.ProfileSpec, target registry.ProfileSpec, host string) []registry.ProfileSpec {
	out := []registry.ProfileSpec{withHost(target, host)}
	for _, p := range all {
		if p.ID != target.ID && WorkspaceHost(p, auth.DBXSection{}) == host {
			out = append(out, withHost(p, host))
		}
	}
	return out
}

func withHost(prof registry.ProfileSpec, host string) registry.ProfileSpec {
	p := prof.Clone()
	p.WorkspaceHost = host
	p.BaseURL = cmp.Or(p.BaseURL, host)
	p.Provider = route.ProviderDatabricks
	return p
}

func loginWorkspace(
	ctx context.Context,
	reg *registry.Registry,
	prov registry.ProviderSpec,
	g workspaceGroup,
	acq *auth.Acquirer,
	opts LoginOpts,
) (LoginResult, error) {
	u2mTarget := pickU2MTarget(g)
	m2mRes := LoginResult{
		Schema:  LoginSchemaVersion,
		Profile: u2mTarget.ID,
		Login:   u2mTarget.Login(),
		Host:    g.host,
		Auth:    reach.AuthM2M,
	}
	if err := refreshWorkspaceM2M(ctx, reg, prov, g.profiles, acq, &m2mRes); err != nil {
		m2mRes.M2MStatus = "err"
		return m2mRes, err
	}
	if !opts.User && m2mRes.M2MStatus == "ok" {
		m2mRes.ExpiresAt, m2mRes.Fingerprint = m2mRes.M2MExpiresAt, m2mRes.M2MFingerprint
		return m2mRes, nil
	}
	res, err := acquireOrLoginU2M(ctx, prov, u2mTarget, acq, opts, g.host)
	if err != nil {
		return m2mRes, err
	}
	res.M2MProfile, res.M2MStatus = m2mRes.M2MProfile, m2mRes.M2MStatus
	res.M2MExpiresAt, res.M2MFingerprint = m2mRes.M2MExpiresAt, m2mRes.M2MFingerprint
	return res, nil
}

func pickU2MTarget(g workspaceGroup) registry.ProfileSpec {
	for _, p := range g.profiles {
		if p.Auth == reach.AuthOAuth {
			return p
		}
	}
	p := g.primary.Clone()
	p.Auth = reach.AuthOAuth
	return p
}

func oauthPrincipalForLogin(prov registry.ProviderSpec, prof registry.ProfileSpec) registry.ProfileSpec {
	for _, p := range prof.Principals(prov) {
		if p.Auth == reach.AuthOAuth {
			return p
		}
	}
	target := prof.Clone()
	target.Auth = reach.AuthOAuth
	return target
}

func acquireOrLoginU2M(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	acq *auth.Acquirer,
	opts LoginOpts,
	host string,
) (LoginResult, error) {
	target := oauthPrincipalForLogin(prov, prof)
	_ = acq.ForgetOAuth(ctx, target)
	if tok, err := acq.AcquireForAuth(ctx, prov, prof, reach.AuthOAuth); err == nil && tok.Value != "" {
		return buildLoginResult(target, host, tok, ""), nil
	}
	return runOAuthLogin(ctx, prov, target, acq, opts, host)
}

func runOAuthLogin(
	ctx context.Context,
	prov registry.ProviderSpec,
	prof registry.ProfileSpec,
	acq *auth.Acquirer,
	opts LoginOpts,
	host string,
) (LoginResult, error) {
	target := prof.Clone()
	target.Auth = reach.AuthOAuth
	if opts.Port > 0 {
		if target.Options == nil {
			target.Options = make(map[string]any)
		}
		portStr := strconv.Itoa(opts.Port)
		target.Options["redirect_port"] = portStr
		if _, hasURL := target.Options["redirect_url"]; !hasURL {
			target.Options["redirect_url"] = "http://localhost:" + portStr
		}
		if target.AuthSpec.U2M != nil {
			target.AuthSpec.U2M.RedirectPort = opts.Port
		}
	}
	var capturedURL string
	openFn := func(authURL string) error {
		capturedURL = authURL
		if opts.OpenURL != nil {
			return opts.OpenURL(authURL)
		}
		return nil
	}
	tok, err := acq.LoginPaste(ctx, prov, target, openFn, opts.Paste)
	if err != nil {
		return LoginResult{}, err
	}
	if persistErr := acq.Cache().PersistErr(); persistErr != nil {
		return LoginResult{}, persistErr
	}
	return buildLoginResult(target, host, tok, capturedURL), nil
}

func refreshWorkspaceM2M(
	ctx context.Context,
	reg *registry.Registry,
	prov registry.ProviderSpec,
	profiles []registry.ProfileSpec,
	acq *auth.Acquirer,
	res *LoginResult,
) error {
	gwProv := aiGatewayProvider(reg)
	for _, prof := range profiles {
		tok, configured, err := mintOneM2M(ctx, prov, prof, acq)
		if err != nil {
			return err
		}
		if !configured {
			continue
		}
		if res.M2MStatus == "" {
			res.Source = tok.Source
			res.M2MProfile = prof.ID
			res.M2MStatus = "ok"
			res.M2MExpiresAt = tok.ExpiresAt
			res.M2MFingerprint = auth.Fingerprint(tok.Value)
		}
		if reg != nil {
			gwID := registry.AIGatewayProfileID(prof.ID)
			if _, gwProf, ok := reg.Profile(route.ProviderAIGateway, gwID); ok {
				_, _, _ = mintOneM2M(ctx, gwProv, withGatewayHost(gwProf, res.Host), acq)
			}
		}
	}
	return nil
}

func withGatewayHost(prof registry.ProfileSpec, host string) registry.ProfileSpec {
	p := prof.Clone()
	p.WorkspaceHost = host
	p.BaseURL = cmp.Or(p.BaseURL, host)
	return p
}

func mintOneM2M(
	ctx context.Context, prov registry.ProviderSpec, prof registry.ProfileSpec, acq *auth.Acquirer,
) (auth.Token, bool, error) {
	providerID := cmp.Or(prof.Provider, prov.ID, route.ProviderDatabricks)
	login := providerID.Login(prof.ID)
	slot := auth.Slot{
		Auth:       reach.AuthM2M,
		SecretName: registry.SecretName(providerID, prof.ID, suffixAccess),
	}
	if err := acq.Cache().Forget(ctx, login, slot); err != nil {
		return auth.Token{}, false, err
	}
	tok, err := acq.AcquireForAuth(ctx, prov, prof, reach.AuthM2M)
	if errors.Is(err, auth.ErrNoCredential) {
		return auth.Token{}, false, nil
	}
	if err != nil {
		return auth.Token{}, true, err
	}
	if tok.Value == "" {
		return auth.Token{}, true, fmt.Errorf("databricks: %s: empty M2M token", login)
	}
	return tok, true, acq.Cache().PersistErr()
}

func buildLoginResult(
	prof registry.ProfileSpec, host string, tok auth.Token, authURL string,
) LoginResult {
	return LoginResult{
		Schema:      LoginSchemaVersion,
		Profile:     prof.ID,
		Login:       prof.Login(),
		Host:        host,
		Auth:        prof.Auth,
		Identity:    tok.Identity,
		Source:      tok.Source,
		ExpiresAt:   tok.ExpiresAt,
		Fingerprint: auth.Fingerprint(tok.Value),
		AuthURL:     authURL,
	}
}

// FormatLoginJSON encodes a single LoginResult as indented JSON with a trailing newline.
func FormatLoginJSON(res LoginResult) ([]byte, error) {
	if res.Schema == 0 {
		res.Schema = LoginSchemaVersion
	}
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("databricks: marshal login result: %w", err)
	}
	return append(data, '\n'), nil
}

// FormatLoginResultsJSON encodes one LoginResult as an object and multiple workspace results as an envelope.
func FormatLoginResultsJSON(results []LoginResult) ([]byte, error) {
	if len(results) == 1 {
		return FormatLoginJSON(results[0])
	}
	for i := range results {
		if results[i].Schema == 0 {
			results[i].Schema = LoginSchemaVersion
		}
	}
	doc := struct {
		Schema     int           `json:"schema"`
		Workspaces []LoginResult `json:"workspaces"`
	}{Schema: LoginSchemaVersion, Workspaces: results}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("databricks: marshal login results: %w", err)
	}
	return append(data, '\n'), nil
}

// FormatLoginReportWithTheme prepends a one-line status summary above the login table and appends any row errors.
func FormatLoginReportWithTheme(results []LoginResult, elapsed time.Duration, theme ansi.Theme) string {
	rows := make([][]string, 0, len(results))
	var errs []string
	for _, res := range results {
		rows = append(rows, formatLoginRow(res, theme))
		if res.Error != "" {
			errs = append(errs, fmt.Sprintf("  %s: %s", theme.Err(string(res.Profile)), res.Error))
		}
	}
	tbl := ansi.Table{
		Columns:  []string{"PROFILE", "HOST", "SP", "OAUTH", "EXPIRES", "STATUS"},
		Rows:     rows,
		MaxWidth: 80,
		Keep:     []int{0, 2, 3, 4, 5},
		Theme:    theme,
	}
	out := formatLoginSummaryLine(results, elapsed, theme) + "\n" + tbl.Render()
	if len(errs) > 0 {
		out += "\n" + strings.Join(errs, "\n")
	}
	return out
}

func formatLoginSummaryLine(results []LoginResult, elapsed time.Duration, theme ansi.Theme) string {
	okNames := make([]string, 0, len(results))
	failNames := make([]string, 0, len(results))
	for _, r := range results {
		if r.Error != "" {
			failNames = append(failNames, string(r.Profile))
		} else {
			okNames = append(okNames, string(r.Profile))
		}
	}
	dur := ""
	if elapsed > 0 {
		dur = "  " + theme.Dim(fmt.Sprintf("%.2fs", elapsed.Seconds()))
	}
	if len(failNames) == 0 {
		return fmt.Sprintf("login: %s (%s)%s",
			theme.OK(fmt.Sprintf("%d/%d ok", len(okNames), len(results))),
			strings.Join(okNames, ", "), dur)
	}
	return fmt.Sprintf("login: %s, %s%s",
		theme.OK(fmt.Sprintf("%d/%d ok", len(okNames), len(results))),
		theme.Err(fmt.Sprintf("%d failed (%s)", len(failNames), strings.Join(failNames, ", "))), dur)
}

func formatLoginRow(res LoginResult, theme ansi.Theme) []string {
	m2mOK := res.M2MStatus == "ok"
	u2mOK := res.Fingerprint != "" || res.Source != ""
	exp := res.M2MExpiresAt
	if !m2mOK || exp.IsZero() {
		exp = res.ExpiresAt
	}
	expCell := "-"
	if !exp.IsZero() {
		expCell = theme.Dim(exp.Local().Format("01-02 15:04"))
	}
	spCell := formatLoginLane(m2mOK, res.M2MFingerprint, "none", theme)
	if res.M2MStatus == "err" {
		spCell = theme.Err("err")
	}
	oauthCell := formatLoginLane(u2mOK, res.Fingerprint, loginIdleWord(m2mOK), theme)
	if res.Error != "" && res.M2MStatus != "err" && !u2mOK {
		oauthCell = theme.Err("err")
	}
	statusCell := theme.Warn("sign in")
	if res.Error != "" {
		statusCell = theme.Err("error")
	} else if m2mOK || u2mOK {
		statusCell = theme.OK("ok")
	}
	return []string{string(res.Profile), shortHost(res.Host), spCell, oauthCell, expCell, statusCell}
}

func formatLoginLane(ok bool, fp, empty string, theme ansi.Theme) string {
	if !ok {
		if empty == "login" {
			return theme.Warn(empty)
		}
		return theme.Dim(empty)
	}
	if fp == "" {
		return theme.OK("ok")
	}
	return theme.OK("ok") + " " + theme.Dim(fp)
}

func loginIdleWord(m2mOK bool) string {
	if m2mOK {
		return "idle"
	}
	return "login"
}
