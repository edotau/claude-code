package gateway

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

// reasoningPrefixes identifies uncataloged discovered endpoints that accept reasoning effort.
var reasoningPrefixes = []string{
	"claude-fable", "claude-opus-4", "claude-sonnet-4", "claude-haiku-4",
	"claude-opus-5-", "claude-sonnet-5-", "claude-haiku-5-", "claude-3-7", "claude-3.7",
	"gpt-5", "gpt-6", "o1", "o3", "o4", "amazon-ergo",
	"gemini-2.5", "gemini-2-5", "gemini-3", "gemini-4",
}

// supportsHighEffort reports whether model supports high reasoning effort according to cat or conservative prefixes.
func supportsHighEffort(cat *models.Catalog, model route.ModelID) bool {
	plain := strings.TrimSpace(string(model))
	plain = strings.TrimPrefix(strings.TrimPrefix(plain, "databricks-"), "system.ai.")
	if plain == "" || strings.Contains(plain, "-image") {
		return false
	}
	if cat != nil {
		canon := route.ModelID(plain)
		if c, ok := cat.Canonical(plain); ok {
			canon = c
		}
		if meta, ok := cat.Lookup(canon); ok {
			return meta.Reasoning
		}
	}
	low := strings.ToLower(plain)
	if strings.HasPrefix(low, "gpt-oss-") {
		return false
	}
	for _, prefix := range reasoningPrefixes {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

// defaultLaunchEffort keeps an explicit --effort, else sets high when the resolved model supports reasoning effort.
func defaultLaunchEffort(ctx context.Context, lf launchFlags, model route.ModelID) route.Effort {
	if lf.effort != "" {
		return lf.effort
	}
	cat, _ := launchCatalog(ctx, lf.vaultPath)
	if supportsHighEffort(cat, model) {
		return route.EffortHigh
	}
	return ""
}

// defaultOwnLoginEffort defaults unrouted interactive launches to high when the agent/model supports it.
func defaultOwnLoginEffort(ctx context.Context, agent route.AgentID, lf launchFlags) route.Effort {
	if lf.effort != "" {
		return lf.effort
	}
	if agent == route.AgentOpencode {
		return ""
	}
	if lf.model != "" {
		cat, _ := launchCatalog(ctx, lf.vaultPath)
		if supportsHighEffort(cat, route.ModelID(lf.model)) {
			return route.EffortHigh
		}
		return ""
	}
	return route.EffortHigh
}

// unlistedSignIn reports a Claude launch on the CLI sign-in whose models were never listed; --proxy keeps the route.
func unlistedSignIn(ctx context.Context, agent route.AgentID, lf launchFlags, r route.Resolved) bool {
	if agent != route.AgentClaude || lf.proxy || r.Provider != route.ProviderAnthropic {
		return false
	}
	if _, listed := anthropicListed(r.Login); listed {
		return false
	}
	reg, err := launchRegistry(ctx, lf.vaultPath)
	return err == nil && cliSignIn(reg, r)
}

// populateLaunchRoute fills route, cells, and model lists for routed launches, or default effort for own-login ones.
func populateLaunchRoute(ctx context.Context, agent route.AgentID, lf launchFlags, target *launch.Target) error {
	if isUltraProfileName(string(lf.profile)) {
		return populateUltraLaunchRoute(ctx, agent, lf, target)
	}
	sel, routed, err := launchSelects(ctx, agent, lf)
	if err != nil {
		return err
	}
	if !routed {
		target.Effort = defaultOwnLoginEffort(ctx, agent, sel)
		return nil
	}
	if target.Route, err = resolveLaunchRoute(ctx, agent, sel); err != nil {
		return err
	}
	if unlistedSignIn(ctx, agent, sel, target.Route) {
		fmt.Fprintf(os.Stderr, "note: no model listing for %s; starting claude on its own sign-in, which renews it\n", target.Route.Login)
		target.Model, target.Effort, target.Route = target.Route.CLIArg(), target.Route.Effort, route.Resolved{}
		return nil
	}
	if target.Cells, err = sessionCells(ctx, target.Route, sel); err != nil {
		return err
	}
	if sel.offload {
		target.Offload = offloadRoute(ctx, agent, sel)
	}
	if target.Offload.Provider != "" && len(offloadProfiles(ctx, target.Offload)) == 0 {
		fmt.Fprintln(os.Stderr, "note: no verified Databricks profile serves Claude; this session stays on its own sign-in")
		target.Offload = route.Resolved{}
	}
	target.Models = launchModelList(ctx, target.Route, cellProfiles(target.Cells))
	target.ModelNames = launchModelNames(ctx, target.Route, target.Models)
	return applyAgentModels(ctx, target)
}
