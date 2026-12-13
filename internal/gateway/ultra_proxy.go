package gateway

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/paths"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/vscode"
)

const (
	ultraModelFrontier = "ultra-rotate-frontier"
	ultraModelDeep     = "ultra-rotate-deep"
	ultraModelStandard = "ultra-rotate-standard"
)

// UltraVSCodeChecks exposes the virtual [ultra-rotate] - Auto picker tab when verified HTTP rotation targets exist.
func UltraVSCodeChecks(
	ctx context.Context, _ *vault.Store, reg *registry.Registry, _ *models.Catalog,
) []dbx.ProfileCheck {
	if len(ultraHTTPCandidates(ctx, reg, route.TierFrontier)) == 0 {
		return nil
	}
	served := []reach.ServedModel{
		{ID: ultraModelFrontier, Served: ultraModelFrontier, Family: "claude", Wire: route.WireAnthropic, Task: "llm/v1/chat", Ready: true},
		{ID: ultraModelDeep, Served: ultraModelDeep, Family: "claude", Wire: route.WireAnthropic, Task: "llm/v1/chat", Ready: true},
		{ID: ultraModelStandard, Served: ultraModelStandard, Family: "claude", Wire: route.WireAnthropic, Task: "llm/v1/chat", Ready: true},
	}
	host := "http://" + DefaultProxyAddr + "/p/" + vscode.UltraRotateProfile
	return []dbx.ProfileCheck{{
		Profile: vscode.UltraRotateProfile, Login: route.ProviderDatabricks.Login(vscode.UltraRotateProfile),
		Surface: route.SurfaceServing, Host: host, Auth: reach.AuthM2M, Health: reach.HealthOK,
		Models: served, CheckedAt: time.Now().UTC(),
		Account: reach.AccountBinding{
			Provider: route.ProviderDatabricks, Profile: vscode.UltraRotateProfile, HostURL: host,
			Auth: reach.AccountAuth{Kind: reach.AuthM2M, Health: reach.HealthOK, Identity: "auto"},
		},
	}}
}

func isUltraProfileName(p string) bool {
	return strings.TrimSpace(p) == vscode.UltraRotateProfile
}

func isUltraProxyCall(in daemon.PlanInput) bool {
	asked := isUltraProfileName(string(in.Profile)) || strings.HasPrefix(string(in.Model), "ultra-rotate") ||
		(len(in.Claims.Profiles) == 1 && isUltraProfileName(string(in.Claims.Profiles[0])))
	if !asked {
		return false
	}
	return ultraFullPoolAuthorized(in.Claims.Profiles) || len(in.Claims.Profiles) > 1
}

func ultraFullPoolAuthorized(profiles []route.ProfileID) bool {
	return len(profiles) == 0 || slices.Contains(profiles, route.ProfileID(vscode.UltraRotateProfile))
}

func ultraTierForModel(model route.ModelID) route.Tier {
	switch strings.ToLower(strings.TrimSpace(string(model))) {
	case ultraModelDeep:
		return route.TierDeep
	case ultraModelStandard:
		return route.TierStandard
	default:
		return route.TierFrontier
	}
}

func ultraHTTPCandidates(ctx context.Context, reg *registry.Registry, tier route.Tier) []ultraCandidate {
	if reg == nil {
		reg, _ = launchRegistry(ctx, "")
	}
	cands := verifiedDatabricksCandidates(ctx, ultraDatabricks[tier])
	if reg != nil {
		cands = append(cands, geminiAPICandidates(ctx, reg, "", ultraGeminiAPI[tier], 0.5)...)
	}
	return cands
}

func planUltraProxyRoute(ctx context.Context, in daemon.PlanInput) (route.RoutePlan, error) {
	tier := ultraTierForModel(in.Model)
	cands := ultraHTTPCandidates(ctx, nil, tier)
	fullPool := ultraFullPoolAuthorized(in.Claims.Profiles)
	if !fullPool {
		cands = slices.DeleteFunc(cands, func(c ultraCandidate) bool {
			return !slices.Contains(in.Claims.Profiles, c.Profile)
		})
	}
	if len(cands) == 0 {
		return route.RoutePlan{}, errors.New("ultra-rotate: no verified HTTP upstreams admitted for this token")
	}
	statePath := filepath.Join(paths.StateDir(), "providers", "ultra-rotation.json")
	picked, err := advanceUltraRotation(ctx, statePath, cands, false)
	if err != nil {
		return route.RoutePlan{}, err
	}
	interactive := in.Claims.Dispatch == ""
	session := cmp.Or(in.Claims.Dispatch, in.Claims.Nonce)
	plan, planErr := planOneUltraCandidate(ctx, picked, session, !interactive, interactive)
	for _, alt := range cands {
		if alt.key() == picked.key() {
			continue
		}
		if altPlan, err := planOneUltraCandidate(ctx, alt, session, !interactive, interactive); err == nil {
			plan.Hops = appendUniqueUltraHops(plan.Hops, altPlan.Hops)
		}
	}
	if !fullPool {
		if gated, err := admitClaimed(plan, in.Claims.Profiles); err == nil {
			plan = gated
		} else {
			return gated, err
		}
	}
	if len(plan.Hops) == 0 {
		return plan, cmp.Or(planErr, errors.New("ultra-rotate: no admitted HTTP hop"))
	}
	return plan, nil
}

func planOneUltraCandidate(
	ctx context.Context, c ultraCandidate, session string, batch, interactive bool,
) (route.RoutePlan, error) {
	rf := ResolveFlags{
		Provider: string(c.Provider), Profile: string(c.Profile), Model: string(c.Model),
		Session: session, Batch: batch,
	}
	return planProxyRoute(ctx, ultraAgentFor(c.Model), rf, interactive, "")
}

func appendUniqueUltraHops(dst, extra []route.Hop) []route.Hop {
	for _, h := range extra {
		dup := slices.ContainsFunc(dst, func(cur route.Hop) bool {
			return cur.Route.Login == h.Route.Login && cur.Route.Served == h.Route.Served && cur.Route.Surface == h.Route.Surface
		})
		if !dup {
			h.Reason = cmp.Or(h.Reason, "ultra-rotate failover")
			dst = append(dst, h)
		}
	}
	return dst
}

func populateUltraLaunchRoute(ctx context.Context, agent route.AgentID, lf launchFlags, target *launch.Target) error {
	if len(ultraHTTPCandidates(ctx, nil, route.TierFrontier)) == 0 {
		return errors.New("ultra-rotate: no verified Databricks or gemini-api HTTP upstreams configured")
	}
	model := route.ModelID(cmp.Or(strings.TrimSpace(lf.model), ultraModelFrontier))
	effort := cmp.Or(lf.effort, route.EffortHigh)
	target.Route = route.Resolved{
		Agent: agent, Provider: route.ProviderDatabricks, Profile: vscode.UltraRotateProfile,
		Login: route.ProviderDatabricks.Login(vscode.UltraRotateProfile), Model: model, Served: model,
		Wire: ultraLaunchWire(agent), Runner: route.RunnerCLI, ViaProxy: true, Effort: effort,
	}
	target.Cells = nil
	target.Models = []string{ultraModelFrontier, ultraModelDeep, ultraModelStandard}
	return nil
}

func ultraLaunchWire(agent route.AgentID) route.Wire {
	switch agent {
	case route.AgentGemini:
		return route.WireGemini
	case route.AgentCodex:
		return route.WireResponses
	case route.AgentCopilot, route.AgentOpencode:
		return route.WireOpenAI
	default:
		return route.WireAnthropic
	}
}
