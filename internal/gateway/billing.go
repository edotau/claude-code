package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/observe/budget"
	"github.com/edotau/claude-code/internal/ops/usage"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

// LeafBilling applies billing rule 8 to a dispatch naming no pool, provider or profile; it only advises the route.
func LeafBilling(ctx context.Context, agent route.AgentID, rf ResolveFlags, now time.Time) ResolveFlags {
	if namesRoute(rf) {
		return rf
	}
	snap, err := loadOverlaySnapshot(ctx, rf.VaultPath)
	if err != nil || !snap.tbl.Subscription().Leaves {
		return rf
	}
	pin, ok := snap.tbl.Pin(agent)
	if _, prof, found := snap.reg.Profile(pin.Provider, pin.Profile); !ok || !found || !subscriptionBilled(prof) {
		return rf
	}
	if p := prefixProviderIn(snap.reg, rf.Model); p != "" && p != pin.Provider {
		return rf
	}
	failover := failoverProfile(snap.reg, snap.tbl, agent, pin.Provider, pin.Profile)
	if failover == "" {
		return rf
	}
	login := pin.Provider.Login(pin.Profile)
	choice := leafLogin(ctx, snap.tbl.Subscription(), login, pin.Provider.Login(failover), rf.VaultPath, now)
	slog.Info("gateway: billing rule", "rule", meter.BillingRuleLeaf, "agent", agent, "subscription", login,
		"to", cmpLogin(choice))
	if choice == "" {
		return rf
	}
	rf.Provider, rf.Profile = string(choice.Provider()), string(choice.Profile())
	return rf
}

// namesRoute mirrors sessionFailover's named-launch test on ResolveFlags; --tier drops the agent's pin by repo rule.
func namesRoute(rf ResolveFlags) bool {
	return rf.Pool != "" || rf.Provider != "" || rf.Profile != "" || rf.Session != "" || rf.Tier != "" ||
		rf.Account != "" || rf.Auth != "" || rf.OAuth || rf.APIKey
}

// subscriptionPolicy reads the overlay's bars through the stamp-cached snapshot; an unreadable vault gives defaults.
func subscriptionPolicy() meter.SubscriptionPolicy {
	snap, err := loadOverlaySnapshot(context.Background(), "")
	if err != nil {
		return meter.SubscriptionPolicy{}
	}
	return snap.tbl.Subscription()
}

// leafLogin picks rule 8's login: the subscription under the leaf bar, its failover with credit left, else none.
func leafLogin(
	ctx context.Context, policy meter.SubscriptionPolicy, login, failover route.LoginID, vaultPath string, now time.Time,
) route.LoginID {
	if leafBarOpen(policy, login, now) {
		return login
	}
	if creditLeft(ctx, failover, vaultPath, now) {
		return failover
	}
	return ""
}

// leafBarOpen reports whether a subscription login is free of holds and under the utilization bar for leaves.
func leafBarOpen(policy meter.SubscriptionPolicy, login route.LoginID, now time.Time) bool {
	state := quotaState()
	sub := state.Subscriptions[login]
	free, _ := state.Available(login, "", now)
	return free && !sub.Yield.After(now) && sub.Limits.PeakAt(now) < policy.Resolved().LeafBelow
}

// PlanDispatch is PlanOrWiden plus one Anthropic subscription hop once each Databricks workspace had a try.
func PlanDispatch(ctx context.Context, agent route.AgentID, rf ResolveFlags) (route.RoutePlan, error) {
	plan, err := PlanOrWiden(ctx, agent, rf)
	return anthropicFallback(ctx, agent, rf, plan, err)
}

// anthropicFallback adds the claude pin's subscription login to a Databricks plan, or leads with it when all is held.
func anthropicFallback(
	ctx context.Context, agent route.AgentID, rf ResolveFlags, plan route.RoutePlan, planErr error,
) (route.RoutePlan, error) {
	snap, err := loadOverlaySnapshot(ctx, rf.VaultPath)
	if err != nil || errors.Is(planErr, models.ErrUnserved) || !fallbackAllowed(snap.tbl, rf) {
		return plan, planErr
	}
	lead, planned := plan.Primary()
	if planned && !lead.Route.Provider.IsDatabricksWorkspace() {
		return plan, planErr
	}
	sub := rf
	if planned {
		sub.Model, sub.Effort = string(lead.Route.Model), string(lead.Route.Effort)
	}
	if !claudeModel(snap.cat, agent, sub.Model) {
		return plan, planErr
	}
	pin, ok := snap.tbl.Pin(route.AgentClaude)
	_, prof, found := snap.reg.Profile(pin.Provider, pin.Profile)
	if !ok || !found || pin.Provider != route.ProviderAnthropic || !subscriptionBilled(prof) ||
		!leafBarOpen(snap.tbl.Subscription(), pin.Provider.Login(pin.Profile), time.Now()) {
		return plan, planErr
	}
	sub.Provider, sub.Profile, sub.Pool, sub.Runner = string(pin.Provider), string(pin.Profile), "", ""
	sub.Fallback, sub.Affinity = string(route.FallbackNone), nil
	alt, err := planCall(ctx, route.AgentClaude, sub)
	hop, ok := alt.Primary()
	if err != nil || !ok {
		return plan, planErr
	}
	plan.Hops, plan.Reason = insertFallbackHop(plan.Hops, hop), ""
	return plan, nil
}

// fallbackAllowed is false for a call that names its route; TierProvider marks a provider set by the agent pool config.
func fallbackAllowed(tbl *table.Table, rf ResolveFlags) bool {
	if (rf.Provider != "" && !rf.TierProvider) || rf.Profile != "" || rf.Session != "" || rf.Account != "" || rf.Auth != "" ||
		rf.OAuth || rf.APIKey || rf.Direct || rf.Surface != "" {
		return false
	}
	mode := cmp.Or(route.FallbackMode(rf.Fallback), tbl.DefaultFallback())
	return mode != route.FallbackNone && mode != route.FallbackPin &&
		cmp.Or(route.Pool(rf.Pool), tbl.DefaultPool()) == route.PoolDatabricks
}

// claudeModel reports whether model is in the claude family; an unnamed model counts only for the claude agent.
func claudeModel(cat *models.Catalog, agent route.AgentID, model string) bool {
	if model == "" {
		return agent == route.AgentClaude
	}
	id, _ := cat.Canonical(model)
	meta, ok := cat.Lookup(id)
	return ok && meta.Family == "claude"
}

// insertFallbackHop puts hop right after every login that serves the lead model has had its first try.
func insertFallbackHop(hops []route.Hop, hop route.Hop) []route.Hop {
	at, seen := 0, map[route.LoginID]bool{}
	for i, h := range hops {
		if h.Route.Model == hops[0].Route.Model && !seen[h.Route.Login] {
			seen[h.Route.Login], at = true, i+1
		}
	}
	if len(hops) > 0 {
		hop.Role = route.HopSibling
		if hop.Route.Agent != hops[0].Route.Agent {
			hop.Role = route.HopAgent
		}
	}
	hop.Reason = "anthropic after databricks"
	out := slices.Insert(slices.Clone(hops), at, hop)
	for i := range out {
		out[i].N = i + 1
	}
	return out
}

// creditLeft reports whether login still has credit; no grant or an unreadable ledger or vault counts as credit left.
func creditLeft(ctx context.Context, login route.LoginID, vaultPath string, now time.Time) bool {
	store, err := OpenVaultReadOnly(ctx, vaultPath)
	if err != nil {
		return true
	}
	book, err := usage.LoadCredits(store)
	_ = store.Close()
	if err != nil {
		return true
	}
	led, err := OpenUsageLedger(ctx)
	if err != nil {
		return true
	}
	defer func() { _ = led.Close() }()
	left, _, ok, err := budget.CreditLeft(ctx, login, usage.CreditSource{Ledger: led, Book: book}, now)
	return err != nil || !ok || left > 0
}

func cmpLogin(l route.LoginID) string {
	if l == "" {
		return "standing pool"
	}
	return string(l)
}

// launchTiers is the step-down order for a held model at launch (D2), strongest first.
var launchTiers = [...]route.Tier{route.TierFrontier, route.TierDeep, route.TierStandard, route.TierFast}

// stepDownLaunch moves a launch whose model is held on a free subscription login to the next lower tier it serves (D2).
func stepDownLaunch(ctx context.Context, agent route.AgentID, lf launchFlags, plan route.RoutePlan) (launchFlags, bool) {
	snap, err := loadOverlaySnapshot(ctx, lf.vaultPath)
	if err != nil {
		return lf, false
	}
	q, now := quotaState(), time.Now()
	model, ok := snap.cat.Canonical(lf.model)
	if !ok {
		model = route.ModelID(lf.model)
	}
	login, held := heldSubscriptionModel(snap.reg, q, plan, model, now)
	if !held {
		return lf, false
	}
	if !lf.modelDefault {
		fmt.Fprintf(os.Stderr, "note: %s is held on %s; running it as asked\n", model, login)
		return lf, false
	}
	next, ok := lowerTierModel(snap.tbl, agent, login, model, q, now)
	if !ok {
		return lf, false
	}
	fmt.Fprintf(os.Stderr, "note: %s is held on %s; starting on %s\n", model, login, next)
	lf.model = string(next)
	return lf, true
}

// heldSubscriptionModel is the subscription login the plan skipped for a hold on the requested model while it is free.
func heldSubscriptionModel(
	reg *registry.Registry, q quota.Snapshot, plan route.RoutePlan, model route.ModelID, now time.Time,
) (route.LoginID, bool) {
	for _, sk := range plan.Skipped {
		if sk.Gate != "quota" || !sk.Route.Valid() || sk.Route.Model() != model {
			continue
		}
		login := sk.Route.Login()
		_, prof, found := reg.Profile(login.Provider(), login.Profile())
		free, _ := q.Available(login, "", now)
		modelFree, _ := q.Available(login, model, now)
		if found && subscriptionBilled(prof) && free && !modelFree {
			return login, true
		}
	}
	return "", false
}

// lowerTierModel is the first model below model in the routing tiers that login's provider and profile has free.
func lowerTierModel(
	tbl *table.Table, agent route.AgentID, login route.LoginID, model route.ModelID, q quota.Snapshot, now time.Time,
) (route.ModelID, bool) {
	below := false
	for _, tier := range launchTiers {
		for _, e := range tierEntries(tbl, tier) {
			if e.Agent != agent || e.Provider != login.Provider() || (e.Profile != "" && e.Profile != login.Profile()) {
				continue
			}
			if e.Model == model {
				below = true
				continue
			}
			if free, _ := q.Available(login, e.Model, now); below && free {
				return e.Model, true
			}
		}
	}
	return "", false
}

// tierEntries are one tier's candidates in the pools that list first-party logins.
func tierEntries(tbl *table.Table, tier route.Tier) []table.TierEntry {
	return append(tbl.Entries(tier, route.PoolClaude), tbl.Entries(tier, route.PoolNative)...)
}

// chainLaunchPlan starts a held launch on the same-provider fallback login, else Databricks, for the same model (D10).
func chainLaunchPlan(
	ctx context.Context, agent route.AgentID, rf ResolveFlags, plan route.RoutePlan, held string, quiet bool,
) (route.RoutePlan, bool) {
	steps := []ResolveFlags{}
	if login, ok := skippedLogin(plan); ok {
		if snap, err := loadOverlaySnapshot(ctx, rf.VaultPath); err == nil {
			if fb := failoverProfile(snap.reg, snap.tbl, agent, login.Provider(), login.Profile()); fb != "" {
				same := rf
				same.Provider, same.Profile = string(login.Provider()), string(fb)
				steps = append(steps, same)
			}
		}
	}
	dbx := rf
	dbx.Provider, dbx.Profile, dbx.Pool = "", "", string(route.PoolDatabricks)
	for _, alt := range append(steps, dbx) {
		next, err := PlanOrWiden(ctx, agent, alt)
		hop, ok := next.Primary()
		if err == nil && ok && (hop.Route.Provider == route.ProviderID(alt.Provider) || hop.Route.Provider.IsDatabricksWorkspace()) {
			if !quiet {
				fmt.Fprintf(os.Stderr, "note: %s; starting on %s\n", held, hop.Route.Login)
			}
			return next, true
		}
	}
	return plan, false
}

// skippedLogin is the first login the plan skipped for a hold.
func skippedLogin(plan route.RoutePlan) (route.LoginID, bool) {
	for _, sk := range plan.Skipped {
		if sk.Gate == "quota" && sk.Route.Valid() {
			return sk.Route.Login(), true
		}
	}
	return "", false
}

// noteHeldMove prints the one-line launch note when a hold moved the launch to another login of its provider (D10).
func noteHeldMove(plan route.RoutePlan, r route.Resolved) {
	for _, sk := range plan.Skipped {
		if sk.Gate == "quota" && sk.Route.Valid() && sk.Route.Login() != r.Login && sk.Route.Login().Provider() == r.Provider {
			fmt.Fprintf(os.Stderr, "note: %s has an %s; starting on %s\n", sk.Route.Login(), sk.Reason, r.Login)
			return
		}
	}
}
