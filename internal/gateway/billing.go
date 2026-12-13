package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/observe/budget"
	"github.com/edotau/claude-code/internal/ops/usage"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

// LeafBilling applies billing rule 8 to a dispatch that named no pool, provider or profile: with the routing
// overlay's subscription.leaves switch on, the agent's subscription login serves while its last-seen utilization is
// under leaf_below, then its failover login while credit is left; otherwise the flags are returned unchanged and the
// standing pool serves. It advises the route only: any lookup that fails leaves the flags as they were.
func LeafBilling(ctx context.Context, agent route.AgentID, rf ResolveFlags, now time.Time) ResolveFlags {
	if namesRoute(rf) {
		return rf // rule 1: a named route stands, and a continued dispatch keeps the login it started on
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
		return rf // a provider-prefixed model is not served on the pin's subscription
	}
	failover := failoverProfile(snap.reg, snap.tbl, agent, pin.Provider, pin.Profile)
	if failover == "" {
		return rf // the rule is for a subscription with a failover login; other agents keep their route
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

// subscriptionPolicy reads the routing overlay's bars through the stamp-cached snapshot, so the proxy follows a
// changed overlay without a restart; an unreadable vault gives the defaults.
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
	state := quotaState()
	sub := state.Subscriptions[login]
	free, _ := state.Available(login, "", now)
	if free && !sub.Yield.After(now) && sub.Limits.PeakAt(now) < policy.Resolved().LeafBelow {
		return login
	}
	if creditLeft(ctx, failover, vaultPath, now) {
		return failover
	}
	return ""
}

// creditLeft reports whether login still has credit; no grant, or a ledger or vault that cannot be read, counts as
// credit left, so a missing record never moves a leaf off the login.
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

// stepDownLaunch moves a launch whose model is held on a free subscription login to the next lower tier that login
// serves (D2); a model the caller passed with --model is kept, with a note. false leaves the launch as it was.
func stepDownLaunch(ctx context.Context, agent route.AgentID, lf launchFlags, plan route.RoutePlan) (launchFlags, bool) {
	snap, err := loadOverlaySnapshot(ctx, lf.vaultPath)
	if err != nil {
		return lf, false
	}
	q, now := quotaState(), time.Now()
	model, ok := snap.cat.Canonical(lf.model) // the default arrives as the alias "opus"; skips name the plain id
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

// heldSubscriptionModel is the subscription login the plan skipped for a hold on the requested model while the login
// is free; skips of other models (the alias's sibling models) are not this launch's.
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

// lowerTierModel is the first model below model in the routing tiers, on login's provider and profile, that the
// login has free.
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

// chainLaunchPlan starts a launch whose login is held on the routing record's same-provider fallback login, else on
// the Databricks pool, for the same model (D10), with a note unless quiet (a re-resolve of a launch already noted);
// false when neither serves it.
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
