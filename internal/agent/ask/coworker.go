package ask

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/diag"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/remote/egress"
	"github.com/edotau/claude-code/internal/remote/network/remote"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

// ApplyRouteOverlay is ApplyRoute for an overlay's confinement: the model is checked and the provider named first.
func ApplyRouteOverlay(ctx context.Context, value route.Route, profile, agentName, model, fallback string) (context.Context, error) {
	if err := providers.CheckModelShared(model); err != nil { // before any arm preflight: an old --retry record too (D6)
		return ctx, err
	}
	if err := value.CheckProvider(); err != nil {
		if _, _, cerr := router.OverlayRoute(ctx); cerr != nil {
			return ctx, cerr
		}
		return ctx, err
	}
	return ApplyRoute(ctx, value, profile, agentName, model, fallback)
}

// ApplyRoute sets want as a minimal $COWORKER_OVERLAY (+CLAUDE_PROFILE); want must fit, never inherit, a parent fence.
func ApplyRoute(ctx context.Context, want route.Route, profile, agentName, model, fallback string) (context.Context, error) {
	ip, iprof, err := router.OverlayRoute(ctx)
	if err != nil {
		return ctx, err
	}
	provider, p := want.Provider, want.Profile
	if provider == "" { // an inherited non-Databricks confinement is re-checked for agentName; a workspace was applied
		if ip == "" || ip == router.RouteDatabricks {
			return ctx, nil
		}
		return applyProvider(ctx, ip, iprof, agentName, model)
	}
	if err := checkLeave(ip, iprof, provider, p); err != nil {
		return ctx, err
	}
	if provider != router.RouteDatabricks {
		return applyProvider(ctx, provider, cmp.Or(p, iprof), agentName, model)
	}
	return applyArm(ctx, p, profile, agentName, model, fallback)
}

// typedArm is the Databricks workspace a typed --profile names, so nested dispatches inherit its fence.
func typedArm(f *askFlags, c *runConf) route.Route {
	if c.profile == "" || cmp.Or(c.host, f.job, f.retry, f.batchSrc) != "" {
		return route.Route{}
	}
	return TypedWorkspace(c.profile)
}

// TypedWorkspace is the Databricks workspace a --profile names, else the zero route.
func TypedWorkspace(profile string) route.Route {
	if fr := flagRoute(&runConf{profile: profile}); fr.Provider == router.RouteDatabricks && fr.Profile != route.AutoArm {
		return route.Route{Provider: fr.Provider, Profile: fr.Profile}
	}
	return route.Route{}
}

// typedMoves reports a typed --profile p that is a start, not a lock: unfenced, and not under --fallback none.
func typedMoves(ctx context.Context, p, profile, fallback string) bool {
	return p != "" && p == profile && fallback != route.FallbackNone && router.ArmProfileContext(ctx) == ""
}

// typedStart reports value is r's own typed --profile workspace and typedMoves lets it move.
func (r *askRun) typedStart(value route.Route, fallback string) bool {
	c := &r.conf
	return !value.IsZero() && value == typedArm(r.f, c) && typedMoves(r.ctx, c.profile, c.profile, fallback)
}

// withValues is ctx whose run values are set laid over its own: what the run exports, with nothing set process-wide.
func withValues(ctx context.Context, set proc.Values) context.Context {
	_, values := agent.RunValues(ctx, nil)
	return proc.WithValues(ctx, values.Merge(set))
}

// confinement is $COWORKER_OVERLAY as provider[:p] plus what a child inherits (D5), read by the router and nested asks.
func confinement(ctx context.Context, provider, p string) proc.Values {
	return proc.Values{route.OverlayVar: agent.ChildDoc(ctx, provider, p)}
}

// checkLeave refuses a provider or pinned profile other than the inherited confinement's; applyArm compares workspaces.
func checkLeave(ip, iprof, provider, p string) error {
	switch {
	case ip == router.RouteDatabricks && provider != router.RouteDatabricks,
		ip != "" && ip != router.RouteDatabricks && (provider != ip || (iprof != "" && p != "" && p != iprof)):
		return errLeave(ip, iprof)
	}
	return nil
}

// applyProvider checks profile p and agentName against a non-Databricks provider, then sets the confinement on ctx.
func applyProvider(ctx context.Context, provider, p, agentName, model string) (context.Context, error) {
	reg, err := providers.Load()
	if err != nil {
		return ctx, fmt.Errorf("overlay provider %s: %w", provider, err)
	}
	if err := canUse(reg, agentName, provider); err != nil {
		return ctx, err
	}
	if p == route.AutoArm {
		picked, err := autoProviderProfile(ctx, reg, provider, agentName, model)
		if err != nil {
			return ctx, err
		}
		return agent.WithAutoFailover(withValues(ctx, confinement(ctx, provider, picked)), provider), nil
	}
	if err := checkProviderProfile(reg, provider, p, agentName); err != nil {
		return ctx, err
	}
	return withValues(ctx, confinement(ctx, provider, p)), nil
}

func checkProviderProfile(reg *providers.Registry, provider, p, agentName string) error {
	if p == "" {
		return nil
	}
	row := reg.Providers[p]
	if row == nil || row.Provider != provider {
		return fmt.Errorf("overlay profile: not a profile of %s", provider) // never echo the document's value
	}
	if agentName != "" && !agent.OptionServes(agentName, row) {
		return fmt.Errorf("overlay profile: %s cannot serve %s", p, agentName)
	}
	return nil
}

// autoProviderProfile picks the least-loaded healthy profile of a non-Databricks provider.
func autoProviderProfile(ctx context.Context, reg *providers.Registry, provider, agentName, model string) (string, error) {
	st := router.LoadState()
	q := router.WorkspaceQuery[agent.Finding]{
		Provider:  provider,
		AgentName: agentName,
		Model:     model,
		Findings: func(p *providers.Provider, ag, m string, now time.Time) []agent.Finding {
			if why := agent.OptionNotReady(p, st, now); why != "" {
				return []agent.Finding{{Profile: p.Name, Check: "auth", Detail: p.Name + " " + why}}
			}
			if ag != "" && !agent.OptionServes(ag, p) {
				return []agent.Finding{{Profile: p.Name, Check: "agent", Detail: p.Name + " cannot serve " + ag}}
			}
			if ag == "" || !typedModel(m) {
				return nil
			}
			if _, why := agent.ProfileServes(ag, p, m); why != "" {
				return []agent.Finding{{Profile: p.Name, Check: "model", Detail: why}}
			}
			return nil
		},
		Unserved: errUnserved,
		Cooling:  armCooling,
		Live:     armLive,
	}
	if agent.Peeking(ctx) {
		names, _, err := router.RankWorkspaces(reg, q, time.Now())
		if err != nil {
			return "", err
		}
		return names[0], nil
	}
	name, _, _, err := router.PickWorkspaceAndStamp(reg, q, time.Now())
	return name, err
}

// resolveLineAuto resolves a batch line overlay's provider:auto to a concrete ready profile inside req.Values' fence.
func resolveLineAuto(req *agent.RunOptions, c *runConf, ov *agentconfig.Overlay) error {
	if ov.Provider == "" || ov.Profile != route.AutoArm {
		return nil
	}
	ctx := proc.WithValues(context.Background(), req.Values)
	ag, m := cmp.Or(ov.Agent, req.Agent), cmp.Or(c.model, ov.Model, req.Model)
	if ov.Provider == router.RouteDatabricks {
		picked, err := autoWorkspace(ctx, ag, m, cmp.Or(ov.Fallback, req.Fallback))
		if err != nil {
			return err
		}
		ov.Profile = picked
		return nil
	}
	reg, err := providers.Load()
	if err != nil {
		return fmt.Errorf("overlay provider %s: %w", ov.Provider, err)
	}
	picked, err := autoProviderProfile(ctx, reg, ov.Provider, ag, m)
	if err != nil {
		return err
	}
	ov.Profile = picked
	return nil
}

// canUse refuses a table agent with no account on provider; another agent name (a batch's "") passes.
func canUse(reg *providers.Registry, agentName, provider string) error {
	if provider == "anthropic" && agentName != agentid.Claude {
		return fmt.Errorf("%s may not use the Anthropic account (Claude Code only)", agentName)
	}
	if slices.Contains(router.TableAgents, agentName) && !router.CanUse(reg, agentName, provider) {
		return fmt.Errorf("overlay provider %s: %s has no %s account", provider, agentName, provider)
	}
	return nil
}

// confinedAgent is canUse for agentName against the non-Databricks confinement in ctx; nil outside one.
func confinedAgent(ctx context.Context, agentName string) error {
	cp, _ := router.ConfinedContext(ctx)
	if cp == "" || !slices.Contains(router.TableAgents, agentName) {
		return nil
	}
	reg, err := providers.Load()
	if err != nil {
		return fmt.Errorf("overlay provider %s: %w", cp, err)
	}
	return canUse(reg, agentName, cp)
}

// confineLine fills a batch line's untyped lead for its own agent, as checkArm and resolveLead do for a single ask.
func confineLine(ctx context.Context, agentName string, req agent.RunOptions) (agent.RunOptions, error) {
	err := cmp.Or(checkNative(ctx, req.Native), confinedAgent(ctx, agentName), CheckArm(ctx, agentName, req.Provider, "", req.Model, false))
	if err != nil {
		return req, err // the line's own profile and model, checked like the typed flags
	}
	profile, provider := router.ConfineLeadContext(ctx, agentName, req.Provider, "")
	if req.Lead != "" || (profile == req.Provider && provider == "") {
		return req, nil
	}
	q := agent.RouteReq{Agent: agentName, Model: req.Model, Profile: profile, Provider: provider, Fallback: req.Fallback}
	lead, prov, err := routedLead(q, agent.VaultAgentIsClaude(agentName))
	if err != nil {
		return req, err
	}
	req.Lead, req.Provider = lead, prov
	return req, nil
}

// routedLead is q's lead and provider (agent.LeadFor); readsProvider pins the lead on the provider instead.
func routedLead(q agent.RouteReq, readsProvider bool) (lead, provider string, err error) {
	if profile, qualified := strings.CutPrefix(q.Profile, router.RouteDatabricks+":"); qualified {
		q.Profile = router.RouteDatabricks + "·" + profile
	}
	lead, pin, err := agent.LeadFor(q)
	switch {
	case err != nil && !pin: // a bad pin fails at Prepare like any other backend error
		return "", q.Profile, err
	case lead == "" || readsProvider: // claude and --live holders read Provider, never Lead
		return "", cmp.Or(lead, q.Profile), nil
	}
	return lead, "", nil
}

// armValues is the run values of workspace p: its confinement and session profile.
func armValues(ctx context.Context, p string) proc.Values {
	return confinement(ctx, router.RouteDatabricks, p).With(providers.EnvSessionProfile, p)
}

// applyArm resolves databricks profile <p> (bare: from profile, else CLAUDE_PROFILE), checks it, sets it on ctx.
func applyArm(ctx context.Context, p, profile, agentName, model, fallback string) (context.Context, error) {
	p, explicit, err := armWorkspace(ctx, p, profile, agentName, model, fallback)
	if err != nil {
		return ctx, err
	}
	if err := checkArmRow(ctx, p, explicit, fallback); err != nil {
		return ctx, err
	}
	moves := typedMoves(ctx, p, profile, fallback) // read before armValues makes p the context's own workspace
	ctx = withValues(ctx, armValues(ctx, p))
	if !explicit || moves {
		ctx = agent.WithAutoFailover(ctx, router.RouteDatabricks)
	}
	return ctx, nil
}

// armWorkspace is the workspace databricks:<p> names (bare: bareArm, auto: autoWorkspace); explicit: neither auto.
func armWorkspace(ctx context.Context, p, profile, agentName, model, fallback string) (string, bool, error) {
	if p == "" {
		if p = bareArm(ctx, profile); p == "" {
			return "", false, errors.New("overlay provider databricks needs a profile: a workspace or auto")
		}
	}
	if p != route.AutoArm {
		return p, true, nil
	}
	p, err := autoWorkspace(ctx, agentName, model, fallback)
	return p, false, err
}

// checkArmRow refuses leaving the inherited workspace, a non-serving row, and an explicit one failing its preflight.
func checkArmRow(ctx context.Context, p string, explicit bool, fallback string) error {
	inherited := router.ArmProfileContext(ctx)
	if inherited != "" && p != inherited {
		return errLeave(router.RouteDatabricks, inherited)
	}
	if err := providers.ServingRow(p); err != nil {
		return err
	}
	if explicit && inherited == "" && fallback == route.FallbackNone {
		return workspaceRefusal(p)
	}
	return nil
}

// workspaceRefusal is the PreflightError of an explicit workspace failing its local check; nil when it passes.
func workspaceRefusal(name string) error {
	reg, err := providers.Load()
	if err != nil {
		return fmt.Errorf("overlay databricks·%s: %w", name, err)
	}
	if fs := agent.CheckWorkspace(reg.Providers[name], router.LoadState(), time.Now()); len(fs) > 0 {
		return &agent.PreflightError{Finding: fs[0]}
	}
	return nil
}

// autoWorkspace resolves databricks:auto: the inherited confinement's workspace inside one, else pickArm's.
func autoWorkspace(ctx context.Context, agentName, model, fallback string) (string, error) {
	if arm := router.ArmProfileContext(ctx); arm != "" {
		return arm, nil
	}
	reg, err := providers.Load()
	if err != nil {
		return "", fmt.Errorf("overlay databricks·auto: %w", err)
	}
	q := armQuery{
		AgentName:   agentName,
		Model:       model,
		Strict:      fallback == route.FallbackNone && typedModel(model),
		PreferFresh: model == "" || agent.IsAuto(model),
	}
	if agent.Peeking(ctx) {
		names, skipped, err := router.RankWorkspaces(reg, workspaceQuery(q), time.Now())
		if err != nil {
			return reportPick("", 0, skipped, err)
		}
		return reportPick(names[0], -1, skipped, nil)
	}
	return reportPick(pickWith(reg, q, time.Now()))
}

// typedModel reports a concrete id or family word: not empty, an alias, auto or a row-qualified spelling.
func typedModel(model string) bool {
	auto := agent.IsAuto(model)
	return model != "" && !auto && !strings.Contains(model, ":") && !slices.Contains(router.Aliases, models.Strip1M(model))
}

// errUnserved names model and up to five served ids the workspaces' findings offer instead.
func errUnserved(model string, skipped []agent.Finding) error {
	return &agent.UnacceptedError{Kind: agent.UnacceptedUnserved, Agent: "this agent", Profile: "databricks·auto", Model: model,
		Detail: "no signed-in Databricks workspace serves it", Nearest: nearestWorkspaceIDs(skipped)}
}

func nearestWorkspaceIDs(skipped []agent.Finding) []string {
	var near []string
	for _, f := range skipped {
		for _, id := range f.Served {
			if len(near) < 5 && !slices.Contains(near, id) {
				near = append(near, id)
			}
		}
	}
	if len(near) > 0 {
		return near
	}
	return readyWorkspaceIDs(skipped)
}

func readyWorkspaceIDs(skipped []agent.Finding) []string {
	var near []string
	for _, f := range skipped {
		served, ok := served.Fresh(f.Profile, time.Now())
		if !ok {
			continue
		}
		for _, m := range served.Models {
			if m.IsReady() && len(near) < 5 && !slices.Contains(near, m.ID) {
				near = append(near, m.ID)
			}
		}
	}
	return near
}

// reportPick prints pickArm's pick and the workspaces it skipped on stderr and returns the pick.
func reportPick(p string, live int, skipped []agent.Finding, err error) (string, error) {
	if err == nil {
		parts := []string{}
		if live >= 0 { // a peek ranks without counting load
			parts = append(parts, fmt.Sprintf("%d live", live))
		}
		if len(skipped) > 0 {
			parts = append(parts, fmt.Sprintf("%d skipped", len(skipped)))
		}
		count := ""
		if len(parts) > 0 {
			count = " (" + strings.Join(parts, ", ") + ")"
		}
		diag.Debugf("overlay: databricks·auto picked %s%s", p, count)
		noteDeadLogin(p)
	}
	for _, f := range skipped {
		fmt.Fprintf(os.Stderr, "preflight: %s failed %s\n", f.Profile, f)
	}
	return p, err
}

// noteDeadLogin says so when the pick is a workspace whose recorded login is dead and no service principal covers it.
func noteDeadLogin(name string) {
	if reg, err := providers.Load(); err == nil && reg.Providers[name] != nil && router.LoginDead(reg.Providers[name]) {
		fmt.Fprintf(os.Stderr, "overlay: databricks·auto: %s has a dead login and no service principal; last resort\n", name)
	}
}

// Seams of the databricks:auto pick; tests stub them, so no credential, quota state or marker is read.
var (
	armFindings = localArmFindings
	armCooling  = func(p *providers.Provider, now time.Time) bool {
		st, account := router.LoadState(), router.AccountOf(p)
		return st[account].Status(now) == router.StateExhausted || st.CoolingUntil(account).After(now)
	}
	armLive func([]*providers.Provider) map[string]int
)

// localArmFindings is p's local preflight (no network): its workspace, then model for agentName when both are known.
func localArmFindings(p *providers.Provider, agentName, model string, now time.Time) []agent.Finding {
	fs := agent.CheckWorkspace(p, router.LoadState(), now)
	if len(fs) > 0 && !slices.ContainsFunc(fs, func(f agent.Finding) bool { return f.Check != "login" }) {
		fs = nil // a dead login only ranks the workspace last (router.LoginDead); it is not skipped
	}
	if agentName == "" {
		return fs
	}
	model = providers.ConcreteModel(agentName, p, model) // a family word: p's own member
	if _, failed := agent.CheckModelNoted(agentName, p, model, now, nil); failed != nil {
		fs = append(fs, *failed)
	}
	return fs
}

type armQuery = router.WorkspaceQuery[agent.Finding]

func workspaceQuery(q armQuery) armQuery {
	q.Findings, q.Unserved, q.Cooling, q.Live = armFindings, errUnserved, armCooling, armLive
	if q.AgentName != "" {
		q.Cooling = func(p *providers.Provider, now time.Time) bool {
			return armCooling(p, now) || agent.StallHeld(router.LoadState(), router.AccountOf(p), q.AgentName, now)
		}
	}
	return q
}

func pickWith(reg *providers.Registry, q armQuery, now time.Time) (string, int, []agent.Finding, error) {
	return router.PickWorkspaceAndStamp(reg, workspaceQuery(q), now)
}

// errLeave refuses an overlay provider/profile that differs from the inherited confinement provider[:profile].
func errLeave(provider, profile string) error {
	return fmt.Errorf("overlay: cannot leave %s; drop --provider/--profile (parent fence)", route.Route{Provider: provider, Profile: profile}.Label())
}

// bareArm is the first of profile and the session's profile that names a Databricks row, else "".
func bareArm(ctx context.Context, profile string) string {
	for _, name := range []string{profile, providers.SessionLeadContext(ctx, nil, false)} { // no session lead inside a dispatch
		if name != "" && providers.ServingRow(name) == nil {
			return name
		}
	}
	return ""
}

// flagFence refuses a --profile, --provider or --direct that leaves the inherited overlay, naming the flag.
func flagFence(ctx context.Context, profile, provider string, direct bool) error {
	if arm := router.ArmProfileContext(ctx); arm != "" {
		return armFlags(arm, profile, provider, direct)
	}
	return confineFlags(ctx, profile, provider)
}

// CheckArm refuses a prefixed model, and a flag taking the dispatch out of an overlay's provider[:profile].
func CheckArm(ctx context.Context, agentName, profile, provider, model string, direct bool) error {
	if err := providers.CheckModelShared(model); err != nil { // every typed, spec, batch-line and --retry model meets it
		return err
	}
	if err := flagFence(ctx, profile, provider, direct); err != nil {
		return err
	}
	arm := router.ArmProfileContext(ctx)
	if arm == "" {
		return nil
	}
	reg, err := providers.Load()
	if err != nil {
		return fmt.Errorf("overlay databricks·%s: %w", arm, err)
	}
	if !agent.VaultAgentIsClaude(agentName) { // claude has no own-cell hop; the chain's preflight validates every other agent
		return nil
	}
	if _, failed := agent.CheckModelNoted(agentName, reg.Providers[arm], model, time.Now(), nil); failed != nil {
		msg := fmt.Sprintf("--model: not served to %s on databricks:%s", agentName, arm)
		if hint := router.FableHint(model); hint != "" {
			msg += " (" + hint + ")"
		}
		return errors.New(msg)
	}
	return nil
}

// checkNative refuses --native under any confinement: opencode's own default login is outside every overlay provider.
func checkNative(ctx context.Context, native bool) error {
	if !native {
		return nil
	}
	switch p, prof, err := router.OverlayRoute(ctx); {
	case err != nil:
		return err
	case p != "":
		return fmt.Errorf("--native: outside overlay %s", route.Route{Provider: p, Profile: prof}.Label())
	}
	return nil
}

// isArm reports whether profile names the armed workspace in any spelling, or the shared pool (databricks:, auto).
func isArm(profile, arm string) bool {
	row := profile
	for _, sep := range []string{":", "·"} {
		if rest, found := strings.CutPrefix(profile, router.RouteDatabricks+sep); found {
			row = rest
		}
	}
	return row == arm || row == "" || row == "auto"
}

// armFlags refuses --direct, a --profile other than the workspace and a --provider other than databricks.
func armFlags(arm, profile, provider string, direct bool) error {
	switch {
	case direct:
		return fmt.Errorf("--direct: refused inside overlay databricks·%s", arm)
	case profile != "" && !isArm(profile, arm) && profile != agent.LeadSession:
		return fmt.Errorf("--profile %s: outside overlay databricks·%s", profile, arm)
	case provider != "" && provider != router.RouteDatabricks:
		return fmt.Errorf("--provider %s: outside overlay databricks·%s", provider, arm)
	}
	return nil
}

// confineFlags refuses a typed lead outside a non-Databricks confinement: another provider's or pinned profile's row.
func confineFlags(ctx context.Context, profile, provider string) error {
	cp, cprof := router.ConfinedContext(ctx)
	label := "overlay " + route.Route{Provider: cp, Profile: cprof}.Label()
	switch {
	case cp == "":
		return nil
	case provider != "" && provider != cp:
		return fmt.Errorf("--provider %s: outside %s", provider, label)
	case profile == "":
		return nil
	}
	reg, err := providers.Load()
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if outsideRow(ctx, reg, profile, cp, cprof) {
		return fmt.Errorf("--profile %s: outside %s", profile, label)
	}
	return nil
}

// outsideRow reports name (or the session's profile for "session") as a registry row outside provider cp[:cprof].
func outsideRow(ctx context.Context, reg *providers.Registry, name, cp, cprof string) bool {
	if name == agent.LeadSession {
		name = providers.SessionLeadContext(ctx, reg, true)
	}
	p := reg.Row(name)
	return p != nil && (p.Provider != cp || (cprof != "" && name != cprof))
}

// overlayEgress is ctx with an overlay's remote as the egress host (like --remote); one already set must agree.
func overlayEgress(ctx context.Context, h string) (context.Context, error) {
	if h == "" {
		return ctx, nil
	}
	h, err := remote.ResolveAuto(h)
	if err != nil {
		return ctx, fmt.Errorf("overlay remote: %w", err)
	}
	if err := egress.Valid(h); err != nil {
		return ctx, fmt.Errorf("overlay remote: %w", err)
	}
	if cur := egress.HostContext(ctx); cur != "" && cur != h {
		return ctx, fmt.Errorf("overlay remote %s: requests already leave through %s", h, cur)
	}
	return withValues(ctx, proc.Values{egress.EnvHost: h}), nil
}

// carryOverlay is ctx with the loaded document for --job relaunches as JSON, its remote and confinement resolved.
func carryOverlay(ctx context.Context, ov agentconfig.Overlay) (context.Context, error) {
	if !ov.Routed() && ov.Empty() && proc.Value(ctx, route.OverlayVar) == "" { // an emptied overlay still replaces the old document
		return ctx, nil
	}
	if ov.Remote != "" {
		ov.Remote = egress.HostContext(ctx)
	}
	// resolved (never auto): the relaunch inherits it as its confinement
	provider, profile, _ := router.OverlayRoute(ctx)
	ov, err := agent.DeriveUnit(ov, agent.UnitOf(ov, provider, profile), agentconfig.HopAppend)
	if err != nil {
		return ctx, err
	}
	doc, err := json.Marshal(ov) // set holds names and @secret refs: validation refused credential values
	if err != nil {
		return ctx, err
	}
	return withValues(ctx, proc.Values{route.OverlayVar: string(doc)}), nil
}

// pinLacks reports the agent's Databricks pin with a fresh listing that does not serve model.
func (r *askRun) pinLacks(model string) bool {
	pin, err := agent.PinnedProfile(r.ctx, r.ag)
	reg, rerr := providers.Load()
	if err != nil || rerr != nil || pin == "" || reg.Providers[pin].Preset != providers.PresetDatabricks {
		// no readable Databricks pin (gemini's is Google or its own login): a databricks-* id takes the pool on purpose
		return agentid.Routing(r.ag).GoogleOrDatabricks && strings.HasPrefix(strings.ToLower(model), models.DatabricksPrefix)
	}
	p := reg.Providers[pin]
	return agent.FreshModelFinding(r.ag, p, providers.ConcreteModel(r.ag, p, model), time.Now()) != nil
}

// ownLoginNative is c.native, or true for a typed opencode own-login model with no confinement: it wins over a pin.
func ownLoginNative(agentName string, c *runConf, value route.Route) bool {
	return c.native || value.IsZero() && agentName == agentid.OpenCode && c.profile == "" && c.provider == "" && c.host == "" &&
		providers.OpencodeOwnModel(c.model)
}

// recoveryFence restores the recorded parent's fence before retry flags or overlays can select a route.
func recoveryFence(ctx context.Context, id string) (context.Context, error) {
	rec, err := agent.LoadRecord(id)
	if err != nil {
		return ctx, err
	}
	if rec.Parent == "" {
		return ctx, nil
	}
	parent, err := agent.LoadRecord(rec.Parent)
	if err != nil {
		return ctx, fmt.Errorf("recovery parent %s: cannot restore fence: %w", rec.Parent, err)
	}
	if pf := parent.RoutePlan; pf != nil { // a recorded fence is restored as is, a closed empty one stays closed
		return proxy.WithFence(ctx, pf.Fence.Profiles, pf.Fence.Open), nil
	}
	ov, _, err := parent.ReplayOverlay(nil, agentconfig.Overlay{})
	if err != nil {
		return ctx, fmt.Errorf("recovery parent %s: %w", rec.Parent, err)
	}
	return ApplyRoute(ctx, ov.Route(), "", rec.Agent, "", route.FallbackAgents)
}
