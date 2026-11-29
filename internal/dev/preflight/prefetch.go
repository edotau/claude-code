package preflight

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// RefreshQuota and WarmGemini are set by the CLI, which sits above the vendor drivers; the zero values do nothing.
var (
	RefreshQuota = func(context.Context, string) {}
	WarmGemini   = func(context.Context) {}
)

// prefetchFacts warms the quota, verdict, token-expiry and agy facts a launch reads; failures leave the fallback.
func prefetchFacts(ctx context.Context, reg *providers.Registry, ps []Pin, now time.Time) {
	var wg sync.WaitGroup
	st := router.LoadState()
	for _, key := range quotaKeys(reg) {
		if st[key].Stale(now) {
			wg.Go(func() { RefreshQuota(ctx, key) })
		}
	}
	_, stop := agent.WithWorkspaceCache(ctx) // CheckWorkspace's I/O takes this scope's ctx, so the preflight deadline ends it
	defer stop()
	budget := time.Duration(0)
	if d, ok := ctx.Deadline(); ok {
		budget = max(time.Until(d), time.Millisecond)
	}
	for _, p := range profiles(reg, ps) {
		wg.Go(func() { agent.CheckWorkspace(p, st, now, budget) }) // the launch gate's own mint, keepalive and listing probe
	}
	if slices.ContainsFunc(ps, func(p Pin) bool { return p.Agent == "gemini" }) {
		wg.Go(func() { WarmGemini(ctx) }) // disk-cached for 10m: spawns agy only when that has lapsed
	}
	wg.Wait()
}

// quotaKeys are the account keys usage.RefreshAccount serves: the two subscriptions and each GitHub login row.
func quotaKeys(reg *providers.Registry) []string {
	keys := []string{"anthropic·ultra", "openai·chatgpt"}
	for _, name := range reg.ProfilesOf("github") {
		if p := reg.Providers[name]; p.Login != "" {
			keys = append(keys, "github·"+providers.GithubAccountName(reg, p.Login))
		}
	}
	return keys
}
