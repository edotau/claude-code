package gateway

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

// routeGroup is the endpoint group a route's surface reaches: the AI Gateway group, else model serving.
func routeGroup(r route.Resolved) reach.Group {
	if r.Surface == route.SurfaceGateway {
		return reach.GroupGateway
	}
	return reach.GroupServing
}

// routeCell is the cell a route runs on by itself: its own login, its endpoint group and its plain model id.
func routeCell(r route.Resolved) reach.CellID {
	return reach.Cell{Provider: r.Provider, Profile: r.Profile, Group: routeGroup(r), Model: r.Model}.ID()
}

// cellProfiles lists the profile of each cell id, in order.
func cellProfiles(cells []reach.CellID) []route.ProfileID {
	out := make([]route.ProfileID, len(cells))
	for i, c := range cells {
		login, _, _ := strings.Cut(string(c), "/")
		out[i] = route.LoginID(login).Profile()
	}
	return out
}

// verifiedCells reads the cells of provider in group whose discovery row is ok, from the reach database.
func verifiedCells(ctx context.Context, provider route.ProviderID, group reach.Group) ([]reach.Cell, error) {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil, err
	}
	var out []reach.Cell
	for _, c := range rows.checks {
		if provider == route.ProviderAIGateway {
			if prof, ok := aiGatewayCellProfile(c.Cell); ok {
				out = append(out, reach.Cell{
					Provider: route.ProviderAIGateway, Profile: prof, Group: reach.GroupGateway, Model: c.Cell.Model,
				})
			}
			continue
		}
		if c.Cell.Provider == provider && c.Cell.Group == group {
			out = append(out, c.Cell)
		}
	}
	return out, nil
}

// launchProfileAllowed checks that profile satisfies the launch's explicit --auth and --account selectors.
func launchProfileAllowed(reg *registry.Registry, provider route.ProviderID, profile route.ProfileID, lf launchFlags) bool {
	if reg == nil {
		return true
	}
	prov, prof, ok := reg.Profile(provider, profile)
	if !ok || prof.Disabled {
		return false
	}
	if lf.auth != "" && !profileMatchesAuthMode(prov, prof, route.AuthMode(lf.auth)) {
		return false
	}
	if lf.account != "" && !matchesAccount(prof, lf.account) {
		return false
	}
	return true
}

// sessionCells names the cells a launch's proxy credential admits; a named profile keeps one, a resume stored cells.
func sessionCells(ctx context.Context, r route.Resolved, lf launchFlags) ([]reach.CellID, error) {
	own := []reach.CellID{routeCell(r)}
	if !r.ViaProxy || !r.Provider.IsDatabricksWorkspace() {
		return own, nil
	}
	stored := lf.resumedCells
	if len(stored) == 1 {
		return stored, nil
	}
	if len(stored) == 0 && lf.profile != "" {
		return own, nil
	}
	verified, err := verifiedCells(ctx, r.Provider, routeGroup(r))
	if err != nil {
		return nil, err
	}
	var reg *registry.Registry
	if len(stored) == 0 && (lf.auth != "" || lf.account != "") {
		reg, _ = launchRegistry(ctx, lf.vaultPath)
	}
	allowedProfiles := cellProfiles(stored)
	var out []reach.CellID
	for _, c := range verified {
		if c.Model != r.Model || (len(allowedProfiles) > 0 && !slices.Contains(allowedProfiles, c.Profile)) {
			continue
		}
		if len(stored) == 0 && !launchProfileAllowed(reg, r.Provider, c.Profile, lf) {
			continue
		}
		if id := c.ID(); !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no profile is verified for %s on %s; run claude-code gateway models --discover --provider %s",
			r.Model, r.Provider, r.Provider)
	}
	return out, nil
}

// launchSessionID names the session a launch runs, or "" when the run keeps none.
func launchSessionID(args []string) (string, []string) {
	if id := flagValue(args, "--session-id"); id != "" {
		return id, args
	}
	if id, _ := resumeSession(args); id != "" {
		return id, args
	}
	resuming := slices.ContainsFunc(args, func(a string) bool {
		name, _, _ := strings.Cut(a, "=")
		return name == "-r" || name == "--resume" || name == "-c" || name == "--continue"
	})
	if resuming || slices.Contains(args, "--no-session-persistence") {
		return "", args
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", args
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	return id, append(append([]string{}, args...), "--session-id", id)
}

func flagValue(args []string, name string) string {
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
		if a == name && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			return args[i+1]
		}
	}
	return ""
}

// admitClaimed keeps only the hops on a profile the session's credential admits.
func admitClaimed(plan route.RoutePlan, profiles []route.ProfileID) (route.RoutePlan, error) {
	kept := make([]route.Hop, 0, len(plan.Hops))
	for _, h := range plan.Hops {
		if slices.Contains(profiles, h.Route.Profile) {
			h.N = len(kept) + 1
			kept = append(kept, h)
		}
	}
	if len(kept) == 0 {
		return plan, fmt.Errorf("no hop on the profiles this session's credential admits (%s): %s",
			joinProfileIDs(profiles), cmp.Or(admittedHold(plan, profiles), plan.Reason, "the plan names other profiles only"))
	}
	kept[0].Role = route.HopLead
	plan.Hops = kept
	return plan, nil
}

// admittedHold names the hold that dropped an admitted profile's hop, so a pinned session's refusal says when it ends.
func admittedHold(plan route.RoutePlan, profiles []route.ProfileID) string {
	for _, sk := range plan.Skipped {
		if sk.Gate == "quota" && sk.Route.Valid() && slices.Contains(profiles, sk.Route.Login().Profile()) {
			return fmt.Sprintf("%s has an %s", sk.Route.Login(), sk.Reason)
		}
	}
	return ""
}

// sessionFailover names the profile a proxied session may fall to when its login is limited; a named launch has none.
func sessionFailover(ctx context.Context, r route.Resolved, lf launchFlags) route.ProfileID {
	named := lf.profile != "" || (lf.provider != "" && !lf.ownLogin) || lf.auth != "" || lf.account != "" ||
		lf.oauth || lf.apiKey
	if !r.ViaProxy || named {
		return ""
	}
	snap, err := loadOverlaySnapshot(ctx, lf.vaultPath)
	if err != nil {
		return ""
	}
	_, prof, ok := snap.reg.Profile(r.Provider, r.Profile)
	switch {
	case !ok:
		return ""
	case subscriptionBilled(prof):
		return localFailover(ctx, r, lf.vaultPath)
	case r.Provider == route.ProviderAnthropic && prof.Billing == meter.BillingAPI:
		return databricksFailover(ctx, r, lf.vaultPath)
	}
	return ""
}

// databricksFailover names the Databricks profile the planner leads with for the session's model, "" when none serves.
func databricksFailover(ctx context.Context, r route.Resolved, vaultPath string) route.ProfileID {
	plan, err := PlanOrWiden(ctx, r.Agent, ResolveFlags{
		Model: string(r.Model), Pool: string(route.PoolDatabricks), VaultPath: vaultPath,
	})
	if err != nil {
		return ""
	}
	for _, h := range plan.Hops {
		if h.Route.Provider.IsDatabricksWorkspace() && h.Route.Model == r.Model {
			return h.Route.Profile
		}
	}
	return ""
}

// localFailover names the magnitude profile serving the agent here, "" where none is served (closed list).
func localFailover(ctx context.Context, r route.Resolved, vaultPath string) route.ProfileID {
	plan, err := PlanOrWiden(ctx, r.Agent, ResolveFlags{Provider: string(route.ProviderMagnitude), VaultPath: vaultPath})
	if err != nil {
		return ""
	}
	for _, h := range plan.Hops {
		if h.Route.Provider == route.ProviderMagnitude {
			return h.Route.Profile
		}
	}
	return ""
}

// failoverProfile is the routing record's first fallback for agent on the same provider under another profile.
func failoverProfile(
	reg *registry.Registry, tbl *table.Table, agent route.AgentID, provider route.ProviderID, own route.ProfileID,
) route.ProfileID {
	for _, pin := range tbl.Fallbacks(agent) {
		if pin.Provider != provider || pin.Profile == "" || pin.Profile == own {
			continue
		}
		if _, prof, ok := reg.Profile(provider, pin.Profile); ok && prof.ManualOnly() {
			continue
		}
		return pin.Profile
	}
	return ""
}

// quotaState reads the observed holds and subscription readings; an unreadable file reads as none.
func quotaState() quota.Snapshot {
	tracker, err := quota.NewTracker(filepath.Join(paths.StateDir(), "providers", "quota.json"))
	if err != nil {
		return quota.Snapshot{}
	}
	return tracker.Snapshot()
}

// claimFailover returns a session's failover profile and the profiles its credential admits with it.
func claimFailover(profiles []route.ProfileID, failover route.ProfileID, multi bool) (route.ProfileID, []route.ProfileID) {
	if failover == "" || multi || slices.Contains(profiles, failover) {
		return "", profiles
	}
	return failover, append(slices.Clone(profiles), failover)
}

// withFailover adds the session's failover login as a sibling hop, leading with it while its own is held (rule 2).
func withFailover(
	ctx context.Context, agent route.AgentID, rf ResolveFlags, claims []route.ProfileID, failover route.ProfileID,
	plan route.RoutePlan, planErr error,
) (route.RoutePlan, error) {
	hop, local, ok := failoverHop(ctx, agent, rf, failover)
	if !ok {
		return plan, planErr
	}
	if len(plan.Hops) == 0 {
		held := admittedHold(plan, claims)
		if held == "" {
			return plan, planErr
		}
		rule := meter.BillingRuleHeld
		if hop.Route.Provider.IsDatabricksWorkspace() {
			rule = meter.BillingRuleAPI
		}
		slog.Info("gateway: billing rule", "rule", rule, "to", hop.Route.Login, "why", held)
		hop.Role, hop.N = route.HopLead, 1
		plan.Hops, plan.Reason = []route.Hop{hop}, ""
		return plan, nil
	}
	if !local && hop.Route.Model != plan.Hops[0].Route.Model {
		return plan, planErr
	}
	hop.Role = route.HopSibling
	if lead := plan.Hops[0].Route.Login; !local && quotaState().Subscriptions[lead].Yield.After(time.Now()) {
		slog.Info("gateway: billing rule", "rule", meter.BillingRuleHeld, "to", hop.Route.Login, "why", "utilization at the bar")
		plan.Hops = append([]route.Hop{hop}, plan.Hops...)
		return plan, planErr
	}
	plan.Hops = append(plan.Hops, hop)
	return plan, planErr
}

// failoverHop plans the failover profile's hop; a local one is planned for any model it serves (local is true).
func failoverHop(
	ctx context.Context, agent route.AgentID, rf ResolveFlags, failover route.ProfileID,
) (route.Hop, bool, bool) {
	alt := rf
	alt.Profile = string(failover)
	if prov, ok := findProfileProvider(ctx, failover); ok {
		alt.Provider = string(prov)
	}
	local := alt.Provider == string(route.ProviderMagnitude)
	if local {
		alt.Model = ""
	}
	sib, err := PlanOrWiden(ctx, agent, alt)
	idx := slices.IndexFunc(sib.Hops, func(h route.Hop) bool {
		return h.Route.Profile == failover && (local || rf.Model == "" || string(h.Route.Model) == rf.Model)
	})
	if err != nil || idx < 0 {
		return route.Hop{}, false, false
	}
	return sib.Hops[idx], local, true
}

// offloadReady reports the switch not off, a verified Databricks Claude cell, and a listed sign-in with a stored token.
func offloadReady(ctx context.Context, agent route.AgentID, lf launchFlags) bool {
	if agent != route.AgentClaude || !subscriptionPolicy().Offloads() {
		return false
	}
	cells, err := verifiedCells(ctx, route.ProviderDatabricks, reach.GroupServing)
	if err != nil || !slices.ContainsFunc(cells, claudeCell) {
		return false
	}
	reg, err := launchRegistry(ctx, lf.vaultPath)
	if err != nil {
		return false
	}
	prov, ok := reg.Provider(nativeProviderFor(agent))
	acquirer := auth.NewAcquirer(nil, nil).Opening(vaultOpener(lf.vaultPath))
	for _, prof := range prov.Profiles {
		if !ok || prov.EffectiveAuth(prof).Kind != string(reach.AuthCLI) {
			continue
		}
		if _, listed := anthropicListed(prof.Login()); !listed {
			continue
		}
		if tok, err := acquirer.Acquire(ctx, prov, prof); err == nil && tok.Value != "" {
			return true
		}
	}
	return false
}

// claudeCell reports a verified cell that serves a Claude model.
func claudeCell(c reach.Cell) bool { return strings.HasPrefix(string(c.Model), "claude-") }

// offloadRoute resolves the Databricks route whose binding names a subscription launch's model aliases.
func offloadRoute(ctx context.Context, agent route.AgentID, lf launchFlags) route.Resolved {
	to, err := resolveLaunchRoute(ctx, agent, launchFlags{vaultPath: lf.vaultPath, provider: route.ProviderDatabricks})
	if err != nil {
		fmt.Fprintf(os.Stderr, "note: no Databricks route for the model aliases (%v); this session stays on its own sign-in\n", err)
		return route.Resolved{}
	}
	return to
}

// offloadProfiles lists the offload provider's profiles with a verified Claude cell, for the session's credential.
func offloadProfiles(ctx context.Context, to route.Resolved) []route.ProfileID {
	if to.Provider == "" {
		return nil
	}
	cells, err := verifiedCells(ctx, to.Provider, routeGroup(to))
	if err != nil {
		slog.Warn("gateway: offload profiles unreadable", "error", err)
	}
	var out []route.ProfileID
	for _, c := range cells {
		if claudeCell(c) && !slices.Contains(out, c.Profile) {
			out = append(out, c.Profile)
		}
	}
	return out
}

// offloadProvider names the admitted workspace provider an interactive session's Claude requests go to first.
func offloadProvider(ctx context.Context, rf ResolveFlags, claims []route.ProfileID) (route.ProviderID, string) {
	if rf.Profile == "" || rf.Batch || len(claims) < 2 || !subscriptionPolicy().Offloads() {
		return "", ""
	}
	reg, err := launchRegistry(ctx, rf.VaultPath)
	if err != nil {
		return "", ""
	}
	for _, p := range claims {
		owner, found := findProfileProviderIn(reg, p)
		if !found || string(owner) == rf.Provider || !owner.IsDatabricksWorkspace() {
			continue
		}
		spec, _ := reg.Provider(owner)
		if prefix := spec.ModelNaming.Prefix(); strings.HasPrefix(strings.TrimPrefix(rf.Model, prefix), "claude-") {
			return owner, prefix
		}
	}
	return "", ""
}

// planOffload plans a Claude model on the admitted workspace that serves it, then on the session's own login.
func planOffload(
	ctx context.Context, agent route.AgentID, rf ResolveFlags, claims []route.ProfileID, interactive bool,
	gwEnv route.ProfileID,
) (route.RoutePlan, error) {
	prov, prefix := offloadProvider(ctx, rf, claims)
	if prov == "" {
		return planProxyRoute(ctx, agent, rf, interactive, gwEnv)
	}
	own := rf
	own.Model = strings.TrimPrefix(rf.Model, prefix)
	back, backErr := planProxyRoute(ctx, agent, own, interactive, gwEnv)
	to := rf
	to.Provider, to.Profile = string(prov), ""
	plan, err := planProxyRoute(ctx, agent, to, interactive, gwEnv)
	plan.Hops = slices.DeleteFunc(plan.Hops, func(h route.Hop) bool { return h.Route.Provider != prov })
	if err != nil || len(plan.Hops) == 0 {
		if own.Model != rf.Model {
			slog.Info("gateway: offload fallback", "model", rf.Model, "to", rf.Profile, "why", cmp.Or(errText(err), plan.Reason, "no hop"))
		}
		return back, backErr
	}
	plan.Hops = plan.Hops[:min(len(plan.Hops), offloadTries)]
	if backErr != nil || len(back.Hops) == 0 {
		slog.Info("gateway: offload has no subscription hop", "model", rf.Model, "profile", rf.Profile,
			"why", cmp.Or(errText(backErr), back.Reason, "no hop"))
		back.Hops = nil
	}
	plan.Hops = append(plan.Hops, back.Hops...)
	for i := range plan.Hops {
		plan.Hops[i].Role, plan.Hops[i].N = route.HopSibling, i+1
	}
	plan.Hops[0].Role = route.HopLead
	return plan, nil
}

// offloadTries caps the workspace hops of an offload plan so the subscription hop fits inside the walker's tries.
const offloadTries = 6
