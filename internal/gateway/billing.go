package gateway

import (
	"context"
	"log/slog"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/observe/budget"
	"github.com/edotau/claude-code/internal/ops/usage"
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
	failover := failoverProfile(snap.tbl, agent, pin.Provider, pin.Profile)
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
