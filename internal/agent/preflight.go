package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/driver/copilotauth"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
	endpoints "github.com/edotau/claude-code/internal/routing/served"
)

// Finding names a failed credential, token, auth, login, served or wire check on a Databricks target.
type Finding struct {
	Check   string   `json:"check"`
	Profile string   `json:"profile"`
	Model   string   `json:"model,omitempty"`
	Detail  string   `json:"detail"`
	Served  []string `json:"served,omitempty"` // READY ids of the model's family the workspace does list
}

func (f Finding) String() string {
	if len(f.Served) == 0 {
		return f.Check + ": " + f.Detail
	}
	return f.Check + ": " + f.Detail + "; nearest: " + strings.Join(f.Served, ", ")
}

// Preflight is what a dispatch's preflight found and chose; the record and the preflight: lines carry it.
type Preflight struct {
	Requested        string    `json:"requested,omitempty"`         // the plain model as asked, set by the first failed check
	RequestedProfile string    `json:"requested_profile,omitempty"` // the profile Requested was asked on
	Chosen           string    `json:"chosen,omitempty"`            // the dispatch the chain starts on
	Failed           []Finding `json:"failed,omitempty"`
	Notes            []string  `json:"notes,omitempty"` // checks skipped or soft: a stale listing
}

// fail records a failed check; the first one names what was requested.
func (pf *Preflight) fail(f Finding) {
	if pf == nil {
		return
	}
	if pf.Requested == "" && pf.RequestedProfile == "" {
		pf.Requested, pf.RequestedProfile = f.Model, f.Profile
	}
	pf.Failed = append(pf.Failed, f)
}

// note records a skipped or soft check once.
func (pf *Preflight) note(s string) {
	if pf == nil || s == "" || slices.Contains(pf.Notes, s) {
		return
	}
	pf.Notes = append(pf.Notes, s)
}

// Lines is one line per failed check, then one per note; nil when the preflight found nothing.
func (pf *Preflight) Lines() []string {
	if pf == nil {
		return nil
	}
	var out []string
	for _, f := range pf.Failed {
		chosen := pf.Chosen
		if chosen == "" {
			chosen = "nothing"
		}
		out = append(out, wire.RequestedLabel(pf.Requested, pf.RequestedProfile)+" failed "+f.Check+" ("+f.Detail+"); chose "+chosen)
	}
	for _, n := range pf.Notes {
		out = append(out, "note: "+n)
	}
	return out
}

// PreflightError is a target the preflight refused with fallback off.
type PreflightError struct{ Finding Finding }

func (e *PreflightError) Error() string {
	return "preflight: " + e.Finding.String() + " (no fallback for this dispatch: --fallback or " + router.EnvFallback + ")"
}

// refreshListing starts one detached re-list of a workspace's listing, deduped per profile; a seam for tests.
var refreshListing = func(profile string) { catalog.SpawnDiscover(profile, false) }

// StubRefreshListingForTest turns the detached listing refresh off for a whole test binary (call from TestMain).
func StubRefreshListingForTest() { refreshListing = func(string) {} }

// CheckWorkspace checks local credentials, token lifetime and cached or live workspace authentication.
func CheckWorkspace(p *providers.Provider, st router.State, now time.Time, timeout ...time.Duration) []Finding {
	budget := DefaultToolsTimeout
	if len(timeout) > 0 && timeout[0] > 0 {
		budget = timeout[0]
	}
	ctx := context.Background()
	if c := currentWorkspaceCache(); c != nil && c.ctx != nil {
		ctx = c.ctx
	}
	return checkWorkspaceCached(ctx, p, st, now, budget, nil, false)
}

type workspaceCacheEntry struct {
	findings []Finding
	notes    []string
}

type workspaceCache struct {
	mu      sync.Mutex
	ctx     context.Context
	entries map[string]workspaceCacheEntry
}

var (
	workspaceCacheMu     sync.Mutex
	activeWorkspaceScope *workspaceCache
)

// WithWorkspaceCache scopes an in-process CheckWorkspace cache across checkArm and route preflight.
func WithWorkspaceCache(ctx context.Context) (context.Context, func()) {
	c := &workspaceCache{ctx: ctx, entries: map[string]workspaceCacheEntry{}}
	workspaceCacheMu.Lock()
	prev := activeWorkspaceScope
	activeWorkspaceScope = c
	workspaceCacheMu.Unlock()
	return ctx, func() {
		workspaceCacheMu.Lock()
		if activeWorkspaceScope == c {
			activeWorkspaceScope = prev
		}
		workspaceCacheMu.Unlock()
	}
}

// SetWorkspaceCacheContext updates the active workspace cache context (e.g. once --user identity is resolved).
func SetWorkspaceCacheContext(ctx context.Context) {
	if c := currentWorkspaceCache(); c != nil {
		c.mu.Lock()
		c.ctx = ctx
		c.mu.Unlock()
	}
}

func currentWorkspaceCache() *workspaceCache {
	workspaceCacheMu.Lock()
	defer workspaceCacheMu.Unlock()
	return activeWorkspaceScope
}

func checkWorkspaceCached(ctx context.Context, p *providers.Provider, st router.State, now time.Time, budget time.Duration, pf *Preflight, cmdRoute bool) []Finding {
	c := currentWorkspaceCache()
	if c == nil || p == nil {
		return checkWorkspace(ctx, p, st, now, budget, pf, cmdRoute)
	}
	key := fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%d|%t", p.Name, p.Host, p.BaseURL, p.Auth.SPClientID, p.Auth.Type,
		p.Auth.Command, verdictFP(ctx, p), st[router.AccountOf(p)].AuthAt.UnixNano(), cmdRoute) + fmt.Sprintf("|peek=%t", Peeking(ctx))
	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		c.mu.Unlock()
		for _, n := range e.notes {
			pf.note(n)
		}
		return slices.Clone(e.findings)
	}
	c.mu.Unlock()
	var sub Preflight
	fs := checkWorkspace(ctx, p, st, now, budget, &sub, cmdRoute)
	for _, n := range sub.Notes {
		pf.note(n)
	}
	c.mu.Lock()
	c.entries[key] = workspaceCacheEntry{findings: slices.Clone(fs), notes: slices.Clone(sub.Notes)}
	c.mu.Unlock()
	return fs
}

// checkWorkspace skips the lifetime gate on a cmdRoute, where the credential command mints the token during the run.
func checkWorkspace(ctx context.Context, p *providers.Provider, st router.State, now time.Time, budget time.Duration, pf *Preflight, cmdRoute bool) []Finding {
	var out []Finding
	if !providers.CredentialPresent(p) {
		out = append(out, Finding{Check: "credential", Profile: p.Name, Detail: "no stored credential for " + p.Name})
	}
	if f, marked := authMarkFinding(ctx, p, st, now); marked {
		out = append(out, f)
	}
	if f, dead := deadLoginFinding(p); dead {
		out = append(out, f)
	}
	if len(out) > 0 {
		return out
	}
	if !cmdRoute {
		minted := mintPairedSP(ctx, p, now, budget)
		f, refreshed := tokenFinding(ctx, p, now, budget)
		switch {
		case f == nil:
		case minted:
			pf.note(p.Name + ": the fresh service-principal token cannot cover the run timeout plus 2m; running on it")
		case refreshed:
			pf.note(p.Name + ": the fresh token cannot cover the run timeout plus 2m; running on it")
		default:
			return []Finding{*f}
		}
	}
	if f := workspaceAuth(ctx, p, now); f != nil {
		out = append(out, *f)
	}
	return out
}

// authMarkFinding is p's live auth mark, lifted once a listing probe accepts the credential (serving 401s re-mark).
func authMarkFinding(ctx context.Context, p *providers.Provider, st router.State, now time.Time) (Finding, bool) {
	account := router.AccountOf(p)
	reason, marked := st.AuthMarked(account, now)
	if !marked {
		return Finding{}, false
	}
	markAt, fp := st[account].AuthAt, verdictFP(ctx, p)
	v := st[account].Verified[workspaceKey(p)]
	verdict := v.Status // a probe since the mark still answers: no new call per preflight while the mark stands
	if fp == "" || v.CredFP != fp || !v.At.After(markAt) || !v.ValidUntil.After(now) {
		verdict = probeWorkspace(ctx, p)
	}
	cur := loadState()
	if newer, still := cur.AuthMarked(account, time.Now()); still && !cur[account].AuthAt.Equal(markAt) {
		reason, verdict = newer, "" // a mark set during the probe stands
	}
	if verdict != "ok" {
		return Finding{Check: "auth", Profile: p.Name, Detail: p.Name + " is auth-marked: " + reason}, true
	}
	_ = router.ClearAuth(account) // best-effort: the TTL backstops a missed clear
	return Finding{}, false
}

// verdictFP is p's credential fingerprint bound to the caller's --user identity: one identity never answers another.
func verdictFP(ctx context.Context, p *providers.Provider) string {
	fp := CredentialFingerprint(p)
	if id := providers.IdentityFrom(ctx); fp != "" && id != "" {
		return fp + "|" + id
	}
	return fp
}

// CredentialFingerprint hashes vault set-times; absent metadata or command credentials disable reuse.
func CredentialFingerprint(p *providers.Provider) string {
	if p.Auth.Command != "" {
		return ""
	}
	meta, err := vault.LoadMeta()
	if err != nil {
		return ""
	}
	name := providers.AuthSecretName(p)
	if name == "" {
		name = p.Auth.Env
	}
	at := meta[name].SetAt
	spAt := time.Time{}
	if p.Auth.SPClientID != "" {
		spAt = meta[providers.SecretName(p.Provider, p.Name, providers.AuthM2M)].SetAt
	}
	if at.IsZero() && spAt.IsZero() {
		return ""
	}
	stamp := strings.Join([]string{at.UTC().Format(time.RFC3339Nano), spAt.UTC().Format(time.RFC3339Nano),
		p.Auth.SPClientID, p.Auth.Type, p.Host, p.BaseURL}, "|")
	return fmt.Sprintf("%x", sha256.Sum256([]byte(stamp)))
}

type runTimeoutKey struct{}

func launchWorkspaceFindings(ctx context.Context, agentName string, p *providers.Provider, st router.State, now time.Time, pf *Preflight) []Finding {
	budget := DefaultToolsTimeout
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout, ok := ctx.Value(runTimeoutKey{}).(time.Duration); ok && timeout > 0 {
		budget = timeout
	}
	if pf == nil {
		pf = &Preflight{}
	}
	return checkWorkspaceCached(ctx, p, st, now, budget, pf, agentid.Routing(agentName).ResponsesRoute && p.CommandAuth())
}

// mintPaired is the headless mint of a paired service principal's token; a seam for tests.
var mintPaired = func(ctx context.Context, p *providers.Provider) error {
	_, err := providers.Refresh(ctx, p)
	return err
}

// mintPairedSP mints the paired service principal's token when the stored one cannot cover the run; true when it did.
func mintPairedSP(ctx context.Context, p *providers.Provider, now time.Time, budget time.Duration) bool {
	if !pairedSPFor(ctx, p) {
		return false
	}
	if exp, _, ok := providers.TokenExpiryMethodFor(p.Name, providers.IdentitySP); ok && exp.Sub(now) >= budget+2*time.Minute {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return mintPaired(ctx, p) == nil
}

// pairedSPFor reports a run that may use p's paired service principal: not pinned to the user login by --user.
func pairedSPFor(ctx context.Context, p *providers.Provider) bool {
	return providers.IdentityFrom(ctx) != providers.IdentityUser && providers.SPPresent(p)
}

// keepalive is tokenFinding's refresh; a seam so tests renew a record instead of minting a JWT.
var keepalive = providers.Keepalive

// tokenFinding is the finding for a token too short for the run after a keepalive; refreshed says it was just renewed.
func tokenFinding(ctx context.Context, p *providers.Provider, now time.Time, budget time.Duration) (f *Finding, refreshed bool) {
	kind := providers.CredentialKind(ctx, p)
	if p.Auth.Type != providers.AuthOAuth && pairedSPFor(ctx, p) {
		kind = providers.IdentitySP // the record mintPairedSP just wrote; an OAuth row's kind already honours --user and the SP skip window
	}
	exp, _, ok := providers.TokenExpiryMethodFor(p.Name, kind)
	if !ok || exp.Sub(now) >= budget+2*time.Minute {
		return nil, false
	}
	kctx, cancel := context.WithTimeout(providers.WithIdentity(context.Background(), providers.IdentityFrom(ctx)), 3*time.Second)
	defer cancel()
	refreshed, err := keepalive(kctx, p)
	exp, _, ok = providers.TokenExpiryMethodFor(p.Name, kind)
	if ok && time.Until(exp) >= budget+2*time.Minute {
		return nil, false
	}
	detail := "token cannot cover the run timeout plus 2m"
	if err != nil {
		detail += "; refresh failed"
	}
	return &Finding{Check: "token", Profile: p.Name, Detail: detail + ": run `" + tokenHint(p) + "`"}, refreshed && err == nil
}

// tokenHint is the command that renews p's token here: the headless service-principal mint when one is paired.
func tokenHint(p *providers.Provider) string {
	if providers.SPPresent(p) {
		return "claude-code databricks login --profile " + p.Name
	}
	return providers.LoginCommand(p.Name)
}

// workspaceAuth reads the current state at the later of now and the clock: a verdict just stored spares a second probe.
func workspaceAuth(ctx context.Context, p *providers.Provider, now time.Time) *Finding {
	if wall := time.Now(); wall.After(now) {
		now = wall
	}
	if loadState().VerifiedOK(router.AccountOf(p), workspaceKey(p), verdictFP(ctx, p), now) || Peeking(ctx) {
		return nil // a label peeks: it never probes, so it never stores a verdict
	}
	if probeWorkspace(ctx, p) != "auth" {
		return nil
	}
	return &Finding{Check: "auth", Profile: p.Name, Detail: "credential rejected: run `" + providers.LoginCommand(p.Name) + "`"}
}

// workspaceKey is the verdict key of p's workspace auth (no model, no effort).
func workspaceKey(p *providers.Provider) string {
	return router.VerdictKey(p.Name, router.AccountOf(p), "", "")
}

// probeWorkspace is one listing probe of p under the caller's identity: "ok", "auth" or "unknown", stored as a verdict.
func probeWorkspace(ctx context.Context, p *providers.Provider) string {
	fp := verdictFP(ctx, p)
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, _ := providers.ProbeCredential(probeCtx, p)
	verdict := "unknown"
	switch status {
	case providers.ProbeVerified:
		verdict = "ok"
	case providers.ProbeRejected:
		verdict = "auth"
	}
	// A refresh during the probe invalidates its result rather than blessing an untested credential.
	if verdictFP(ctx, p) != fp {
		return "unknown"
	}
	router.StoreVerdict(router.AccountOf(p), workspaceKey(p), router.Verdict{CredFP: fp, Status: verdict, Source: "listing", At: time.Now()})
	return verdict
}

// deadLoginFinding is the failure for a remembered dead user login that no paired service principal covers.
func deadLoginFinding(p *providers.Provider) (Finding, bool) {
	login, dead := providers.LoginStatus(p)
	if !dead || providers.SPPresent(p) {
		return Finding{}, false
	}
	return Finding{Check: "login", Profile: p.Name, Detail: fmt.Sprintf("%s login needs renewal (%s since %s): run `%s`",
		p.Name, login.State, login.Since.Local().Format("15:04"), providers.LoginCommand(p.Name))}, true
}

// checkModel is model as p serves it to agentName; failed names the check that refused it, note a check it skipped.
func checkModel(agentName string, p *providers.Provider, model string, now time.Time) (wire string, failed *Finding, note string) {
	base, effort, ok := agentid.SplitNativeEffort(model) // agy takes <id>-<effort>; the endpoint is <id>
	if !agentid.Routing(agentName).EffortSuffix || !ok {
		return checkServed(agentName, p, model, now)
	}
	if wire, failed, note = checkServed(agentName, p, base, now); failed != nil {
		failed.Model = model
		return "", failed, note
	}
	return wire + "-" + effort, nil, note
}

// checkServed is checkModel for a model with no effort suffix.
func checkServed(agentName string, p *providers.Provider, model string, now time.Time) (wire string, failed *Finding, note string) {
	if model == "" || model == AutoModel || slices.Contains(router.Aliases, models.Strip1M(model)) {
		return model, nil, ""
	}
	fail := func(check, detail string) (string, *Finding, string) {
		return "", failFinding(p, model, check, detail, now), ""
	}
	served := cmp.Or(servedSpelling(agentName, p, model, now), model) // an unspellable id still names itself
	wire, why := preflightModelWire(agentName, p, served)
	spelled := cmp.Or(wire, providers.SpellPin(p, served))  // a Responses agent's wire check runs before Serves' wording
	note, gone, notReady := listingVerdict(p, spelled, now) // one listing read; spelled is wire once why is empty
	switch {
	case gone: // a fresh listing without it beats the wire wording: the endpoint does not exist
		return fail("served", p.Name+listsNoEndpoint+spelled)
	case coldCustomWire(agentName, p, spelled, note):
		return spelled, nil, note
	case preflightResponsesMismatch(agentName, p, spelled):
		return fail("wire", p.Name+" serves no "+model+" over Responses")
	case why != "":
		return fail("served", why)
	case p.Preset != providers.PresetDatabricks:
		return wire, nil, ""
	case notReady:
		return fail("served", wire+" is not a READY endpoint on "+p.Name)
	}
	return wire, nil, note
}

// listsNoEndpoint is the served refusal of a model a fresh listing lacks, between the profile and the id.
const listsNoEndpoint = " lists no endpoint "

// failFinding is the Finding for a refused model; a served refusal names the family's served ids.
func failFinding(p *providers.Provider, model, check, detail string, now time.Time) *Finding {
	f := &Finding{Check: check, Profile: p.Name, Model: model, Detail: detail}
	if check == "served" {
		f.Served = servedAlternatives(p, model, now)
	}
	return f
}

// githubSnapshot is the ids of p's GitHub login's fresh Copilot catalog snapshot; ok false when cold or not a GitHub row.
func githubSnapshot(p *providers.Provider, now time.Time) (ids []string, ok bool) {
	if p.Provider != "github" {
		return nil, false
	}
	if now.Sub(copilotauth.Time(p)) >= serving.CacheTTL() {
		return nil, false
	}
	ids = copilotauth.IDs(p)
	return ids, len(ids) > 0
}

// githubUnlisted is a typed id a fresh Copilot catalog snapshot of p's login lacks.
func githubUnlisted(p *providers.Provider, wire string, now time.Time) bool {
	ids, ok := githubSnapshot(p, now)
	return ok && wire != "" && !slices.ContainsFunc(ids, func(id string) bool { return strings.EqualFold(id, wire) })
}

// listingVerdict reads p's cached listing for a Databricks wire: a skipped-check note, unlisted, or listed not READY.
func listingVerdict(p *providers.Provider, wire string, now time.Time) (note string, gone, notReady bool) {
	if githubUnlisted(p, wire, now) {
		return "", true, false
	}
	if p.Preset != providers.PresetDatabricks || wire == "" {
		return "", false, false
	}
	listed, ready, fresh := router.ServedListed(p, wire, now)
	if !fresh {
		return "no fresh listing for " + p.Name + ": endpoint check skipped", false, false
	}
	return "", !listed, listed && !ready
}

// servedSpelling is id as agentName asks p for it: databricks-<id> where served; claude never takes GPT/Gemini.
func servedSpelling(agentName string, p *providers.Provider, id string, now time.Time) string {
	if fam := models.FamilyKind(id); agentid.Routing(agentName).ModelFamily == string(models.FamilyClaude) && (fam == models.FamilyGPT || fam == models.FamilyGemini) {
		return providers.SpellPin(p, id)
	}
	return router.SpellServed(p, id, now)
}

// launchWire is the model a launch requests from p for id: servedSpelling, else p's plain wire spelling.
func launchWire(agentName string, p *providers.Provider, id string) string {
	id = models.Strip1M(id)
	return cmp.Or(servedSpelling(agentName, p, id, time.Now()), p.WireModel(id))
}

// coldCustomWire is a Responses agent's non-catalog id on a Databricks row with no fresh listing: it runs unverified.
func coldCustomWire(agentName string, p *providers.Provider, wire, note string) bool {
	if note == "" || !speaksResponses(agentName) || p.Preset != providers.PresetDatabricks {
		return false
	}
	if _, has := p.Route(providers.ProtocolResponses); !has {
		return false
	}
	_, _, catalogID := models.Resolve(wire)
	return !catalogID
}

// preflightResponsesMismatch preserves the Responses wire refusal before the served-model refusal.
func preflightResponsesMismatch(agentName string, p *providers.Provider, wire string) bool {
	return agentid.Routing(agentName).ResponsesRoute && p.Preset == providers.PresetDatabricks &&
		wire != "" && !providers.ResponsesServable(p, wire)
}

// preflightModelWire permits agy's gateway transport without requiring a custom-base-URL dialect.
func preflightModelWire(agentName string, p *providers.Provider, model string) (wire, why string) {
	if agentid.Routing(agentName).AnthropicRoute || (agentid.Routing(agentName).GoogleOrDatabricks && GeminiGatewayRow(p)) {
		if wire = providers.SpellPin(p, model); wire == "" {
			why = p.Name + " serves no " + model
		}
	} else {
		wire, why = ProfileServes(agentName, p, model)
	}
	return wire, why
}

// maxAlternatives caps the served ids a refusal names.
const maxAlternatives = 5

// servedAlternatives is up to maxAlternatives READY ids of model's family in p's fresh listing; nil without one.
func servedAlternatives(p *providers.Provider, model string, now time.Time) []string {
	if ids, ok := githubSnapshot(p, now); ok {
		fam := familyKey(model)
		out := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return familyKey(id) != fam || id == model })
		return out[:min(len(out), maxAlternatives)]
	}
	s, ok := endpoints.FreshShared(p.Name, now)
	if !ok {
		return nil
	}
	chat := chatServed(s)
	var ready []string
	for _, m := range s.Models {
		if m.IsReady() && chat(m) && m.ID != model {
			ready = append(ready, m.ID)
		}
	}
	same := slices.DeleteFunc(slices.Clone(ready), func(id string) bool { return familyKey(id) != familyKey(model) })
	if len(same) == 0 {
		same = ready // an unknown family still names what the workspace serves
	}
	return same[:min(len(same), maxAlternatives)]
}

// chatServed judges s's entries as chat endpoints; a listing that records no task judges none non-chat.
func chatServed(s endpoints.Served) func(endpoints.ServedModel) bool {
	tasked := slices.ContainsFunc(s.Models, func(m endpoints.ServedModel) bool { return m.Task != "" })
	return func(m endpoints.ServedModel) bool { return !tasked || m.Task == chatTask }
}

// nonChatEndpoint is the task of wire in p's fresh listing when that endpoint is not a chat endpoint.
func nonChatEndpoint(p *providers.Provider, wire string, now time.Time) (task string, bad bool) {
	s, ok := endpoints.FreshShared(p.Name, now)
	if !ok || p.Preset != providers.PresetDatabricks {
		return "", false
	}
	chat := chatServed(s)
	for _, m := range s.Models {
		if m.ID == wire && !chat(m) {
			return cmp.Or(m.Task, "none"), true
		}
	}
	return "", false
}

// familyKey is id's model family: Claude, GPT or Gemini, else its vendor word (kimi-k3-1-pro -> kimi).
func familyKey(id string) string {
	if fam := models.FamilyKind(id); fam == models.FamilyClaude || fam == models.FamilyGPT || fam == models.FamilyGemini {
		return string(fam)
	}
	vendor, _, _ := strings.Cut(catalog.ID(id), "-")
	return "other:" + vendor
}

// checkRouteServed marks r Served on a Databricks row; none turns an unlisted or not-READY model into ErrModelRoute.
func checkRouteServed(reg *providers.Registry, r ModelRoute, none bool, now time.Time) (ModelRoute, error) {
	p := reg.Row(r.Profile)
	if p == nil || p.Preset != providers.PresetDatabricks || r.Dialect == "own-login" {
		return r, nil
	}
	if _, _, fresh := router.ServedListed(p, "", now); !fresh {
		r.Served = ServedUnverified
		return r, nil
	}
	f := FreshModelFinding(r.Agent, p, r.Model, now)
	if f == nil {
		return r, nil
	}
	detail := f.Detail
	if len(f.Served) > 0 {
		detail += "; " + p.Name + " serves " + strings.Join(f.Served, ", ")
	}
	if none {
		return r, fmt.Errorf("%w: %s (no fallback)", ErrModelRoute, detail)
	}
	r.Served, r.Note = ServedNo, joinNotes(r.Note, detail)
	return r, nil
}

// noListingNote says aloud a typed id the catalog lacks on a non-Databricks row with no listing or snapshot to check it.
func noListingNote(reg *providers.Registry, r ModelRoute, typed string, notAuto bool, now time.Time) ModelRoute {
	p := reg.Row(r.Profile)
	if p == nil || !notAuto || r.Alias != "" || p.Preset == providers.PresetDatabricks || catalogWord(typed) {
		return r
	}
	if _, ok := githubSnapshot(p, now); ok {
		return r
	}
	r.Note = joinNotes(r.Note, "unverified: "+typed+" is not in the catalog and "+p.Name+" has no listing")
	return r
}

// catalogWord is typed empty, auto, a family word, an alias or a catalog id: nothing to flag.
func catalogWord(typed string) bool {
	name := strings.ToLower(models.Strip1M(typed))
	_, _, known := models.Resolve(typed)
	return known || name == "" || name == AutoModel || providers.IsFamily(name) || slices.Contains(models.AliasNames, name)
}

// CheckModelNoted is checkModel whose skipped-check note starts one listing refresh and lands in pf (nil: stderr).
func CheckModelNoted(agentName string, p *providers.Provider, model string, now time.Time, pf *Preflight) (string, *Finding) {
	wire, failed, note := checkModel(agentName, p, model, now)
	if note == "" {
		return wire, failed
	}
	refreshListing(p.Name)
	if pf != nil {
		pf.note(note)
	} else {
		fmt.Fprintln(os.Stderr, "preflight: note: "+note)
	}
	return wire, failed
}

// FreshModelFinding is checkModel's refusal judged on p's fresh cached listing, with no refresh; nil without one.
func FreshModelFinding(agentName string, p *providers.Provider, model string, now time.Time) *Finding {
	if _, _, fresh := router.ServedListed(p, "", now); !fresh {
		return nil
	}
	if IsAuto(model) { // auto picks a served model at run time
		return nil
	}
	_, failed, _ := checkModel(agentName, p, model, now)
	return failed
}

// armFinding is the first failed local check of the overlay databricks:<p> workspace, recorded in rc.pf; nil passes.
func (rc routeCtx) armFinding() *Finding {
	ctx := rc.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	p := rc.reg.Row(router.ArmProfileContext(ctx))
	if p == nil || p.Preset != providers.PresetDatabricks {
		return nil
	}
	resolved, err := agentconfig.CommandProvider(ctx, p)
	if err != nil {
		return &Finding{Check: "credential", Profile: p.Name, Detail: "invalid tokenCommand overlay"}
	}
	fs := launchWorkspaceFindings(ctx, rc.want, resolved, loadState(), time.Now(), rc.pf)
	if len(fs) == 0 {
		return nil
	}
	rc.pf.fail(fs[0])
	return &fs[0]
}

// databricksDispatch reports d billing a Databricks workspace of reg.
func databricksDispatch(reg *providers.Registry, d Dispatch) bool {
	_, profile, _ := strings.Cut(d.Account, "·")
	p := reg.Row(profile)
	return p != nil && p.Preset == providers.PresetDatabricks
}

// proxyNote is the note for a proxy that is not running; the launch starts it, so it is never a failure.
func proxyNote() string {
	if st, err := proxy.ReadState(); err == nil && st.PID > 0 && proc.Alive(st.PID) {
		return ""
	}
	return "proxy not running: the launch starts it (claude-code gateway proxy --status)"
}

// jevNote probes Open-Jev with a short TCP dial; when down it seeds backoff and notes keyword fallback.
func jevNote(ctx context.Context) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := jev.Probe(ctx); err != nil && !errors.Is(err, jev.ErrOff) {
		return "open-jev not running: routing via keywords"
	}
	return ""
}

// explicitFinding is the first failed preflight check of an explicit Databricks backend, nil when it passes.
func explicitFinding(ctx context.Context, q RouteReq, p *providers.Provider, pf *Preflight) *Finding {
	if p.Preset != providers.PresetDatabricks {
		return nil
	}
	resolved, err := agentconfig.CommandProvider(ctx, p)
	if err != nil {
		return &Finding{Check: "credential", Profile: p.Name, Detail: "invalid tokenCommand overlay"}
	}
	p = resolved
	now := time.Now()
	if fs := launchWorkspaceFindings(ctx, q.Agent, p, loadState(), now, pf); len(fs) > 0 {
		return &fs[0]
	}
	_, failed := CheckModelNoted(q.Agent, p, routedWire(q, p, now), now, pf)
	return failed
}

// routedWire is q.Model as ResolveRun spells it on p (auto peeks), so preflight judges the wire id that runs.
func routedWire(q RouteReq, p *providers.Provider, now time.Time) string {
	reg, err := providers.Load()
	if q.Model == "" || err != nil {
		return q.Model
	}
	r, err := ResolveRun(reg, ModelQuery{Agent: q.Agent, Model: q.Model, Profile: p.Name, ctx: PeekContext(context.Background())}, now)
	if err != nil {
		return q.Model
	}
	return r.Model
}

// previewServes refuses an explicit --model that is no alias, no catalog id and no READY endpoint of profiles.
func previewServes(tb *router.RouteTable, model string, profiles []*providers.Provider) error {
	if model == "" || model == AutoModel || tb.AliasOf(model) != "" || providers.FamilyName(model) != "" {
		return nil // a family is resolved per candidate row, like an alias
	}
	if id, _, ok := models.Resolve(model); ok {
		if models.FamilyKind(id) == models.FamilyClaude {
			return fmt.Errorf("--model %q names no alias or version the table routes", model)
		}
		return nil
	}
	now := time.Now()
	for _, p := range profiles {
		if _, ready, fresh := router.ServedListed(p, router.SpellServed(p, model, now), now); fresh && ready {
			return nil
		}
	}
	return notServedErr(model, profiles)
}

// notServedErr is the one-line refusal of a model no preview profile serves, naming the listing that shows what is.
func notServedErr(model string, profiles []*providers.Provider) error {
	if len(profiles) == 0 {
		return fmt.Errorf("--model %s: no catalog id, and no Databricks profile on this route serves it; "+
			"claude-code models --live --profile <p> lists what <p> serves", model)
	}
	return fmt.Errorf("--model %s: not a READY endpoint on %s; claude-code models --live --profile %s lists what it serves",
		model, profiles[0].Name, profiles[0].Name)
}

// firstName is the first profile's name, "" for none.
func firstName(profiles []*providers.Provider) string {
	if len(profiles) == 0 {
		return ""
	}
	return profiles[0].Name
}

func previewProfilesContext(ctx context.Context, q RouteReq, lead string) []*providers.Provider {
	reg := loadRegistryWarn()
	names := []string{router.ArmProfileContext(ctx), q.Profile, lead}
	if pins, err := AgentPinsContext(ctx); err == nil {
		names = append(names, pins[q.Agent].Profile)
	}
	var out []*providers.Provider
	for _, n := range names {
		if p := reg.Row(n); p != nil && p.Preset == providers.PresetDatabricks && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// ProfileServes is model as p spells it when a fresh listing does not mark it NOT_READY and agentName Serves it there.
func ProfileServes(agentName string, p *providers.Provider, model string) (wire, why string) {
	if wire = providers.SpellPin(p, model); wire == "" {
		return "", "serves no " + model
	}
	if ready, fresh := router.ServedReady(p, wire, time.Now()); fresh && !ready {
		return "", "serves no " + wire + " (not a READY endpoint on " + p.Name + ")"
	}
	if VaultAgentIsClaude(agentName) {
		if !OptionServes(agentName, p) {
			return "", fmt.Sprintf("provider %s serves no anthropic route for %s", p.Name, agentName)
		}
		return wire, ""
	}
	if ok, why := Serves(agentName, p, wire); !ok {
		return "", why
	}
	return wire, ""
}

// previewRoute is the pick through ask's chain, each candidate on the model it would run; later drops go to Skipped.
func previewRoute(ctx context.Context, q RouteReq, lead string) (Chain, router.PickResult, error) {
	tb, err := router.Load()
	if err != nil {
		return Chain{}, router.PickResult{}, err
	}
	profiles := previewProfilesContext(ctx, q, lead)
	if err := previewServes(tb, q.Model, profiles); err != nil {
		return Chain{}, router.PickResult{}, err
	}
	chain, pick, err := chainFor(ctx, q, tb.PreviewAlias(q.Model, WithoutReviewLoop(q.Task)), lead)
	if err != nil {
		return Chain{}, router.PickResult{}, err
	}
	if _, _, exact := router.ModelRow(q.Model); exact != "" && !slices.ContainsFunc(chain.Dispatches, func(d Dispatch) bool {
		return models.SameModel(d.Model, exact)
	}) {
		return Chain{}, router.PickResult{}, fmt.Errorf("--model %s: no %s candidate runs it; claude-code models --live "+
			"--profile %s lists what is served", q.Model, cmp.Or(q.Agent, "routed"), cmp.Or(firstName(profiles), "<p>"))
	}
	return chain, previewOutcome(chain, pick), nil
}

func previewOutcome(chain Chain, pick router.PickResult) router.PickResult {
	res := pick
	res.Candidates = nil
	for _, d := range chain.Dispatches {
		if d.rung < 1 || d.rung > len(pick.Candidates) {
			continue
		}
		c := pick.Candidates[d.rung-1]
		if !VaultAgentIsClaude(c.Agent) || c.Profile != "" && !slices.Contains(models.AliasNames, d.Model) {
			c.Model, c.Effort = d.Model, d.Effort
		}
		res.Candidates = append(res.Candidates, c)
	}
	res.Skipped = slices.Clone(pick.Skipped)
	for _, s := range chain.Skipped {
		if slices.ContainsFunc(pick.Skipped, func(k router.Skip) bool { return s == k.Agent+": "+k.Reason }) {
			continue
		}
		who, why, _ := strings.Cut(s, ": ")
		res.Skipped = append(res.Skipped, router.Skip{Agent: who, Gate: "model", Reason: why})
	}
	return res
}
