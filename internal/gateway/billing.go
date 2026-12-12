package gateway

import (
	"context"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/observe/budget"
	"github.com/edotau/claude-code/internal/ops/usage"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

// LeafBilling applies billing rule 8 to a dispatch that named no pool, provider or profile: with the routing
// overlay's subscription.leaves switch on, the agent's subscription login serves while its last-seen utilization is
// under leaf_below, then its failover login while credit is left; otherwise the flags are returned unchanged and the
// standing pool serves. It advises the route only: any lookup that fails leaves the flags as they were.
func LeafBilling(ctx context.Context, agent route.AgentID, rf ResolveFlags, now time.Time) ResolveFlags {
	if rf.Pool != "" || rf.Provider != "" || rf.Profile != "" {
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
	login := pin.Provider.Login(pin.Profile)
	choice := leafLogin(ctx, snap.tbl, pin, rf.VaultPath, now)
	slog.Info("gateway: billing rule", "rule", meter.BillingRuleLeaf, "agent", agent, "subscription", login,
		"to", cmpLogin(choice))
	if choice == "" {
		return rf
	}
	rf.Provider, rf.Profile = string(choice.Provider()), string(choice.Profile())
	return rf
}

// leafLogin picks rule 8's login: the subscription under the leaf bar, its failover with credit left, else none.
func leafLogin(ctx context.Context, tbl *table.Table, pin table.Pin, vaultPath string, now time.Time) route.LoginID {
	login := pin.Provider.Login(pin.Profile)
	state := quota.Snapshot{}
	if tracker, err := quota.NewTracker(filepath.Join(paths.StateDir(), "providers", "quota.json")); err == nil {
		state = tracker.Snapshot()
	}
	free, _ := state.Available(login, "", now)
	if free && state.Subscriptions[login].Limits.Peak() < tbl.Subscription().Resolved().LeafBelow {
		return login
	}
	for _, fb := range tbl.Fallbacks(pin.Agent) {
		if fb.Provider != pin.Provider || fb.Profile == "" || fb.Profile == pin.Profile {
			continue
		}
		if creditLeft(ctx, fb.Provider.Login(fb.Profile), vaultPath, now) {
			return fb.Provider.Login(fb.Profile)
		}
		break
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
