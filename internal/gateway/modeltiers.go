package gateway

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/verb"
)

func validateModelGroup(group string, discover bool) error {
	switch group {
	case discoverAll, discoverServing, discoverGateway:
		return nil
	case "tier":
		if !discover {
			return nil
		}
	}
	return fmt.Errorf("invalid group %q (want serving|gateway|all, or tier without --discover)", group)
}

func modelRowSurface(r modelRow) string {
	if r.Provider == route.ProviderAIGateway || strings.HasPrefix(string(r.Served), gatewayServedPrefix) {
		return discoverGateway
	}
	if r.Provider == route.ProviderDatabricks {
		return discoverServing
	}
	return "native"
}

func groupModelRows(rows []modelRow, cat *models.Catalog, group string) []modelRow {
	out := make([]modelRow, 0, len(rows))
	for _, r := range rows {
		if group != discoverAll && group != "tier" && modelRowSurface(r) != group {
			continue
		}
		if group == "tier" && (!r.Ready || !ChatWireEligible(r.Provider, r.Wire) ||
			(r.Task != "" && !strings.Contains(r.Task, "chat"))) {
			continue
		}
		meta, _ := cat.Lookup(r.ModelID)
		r.Tier = meta.Tier
		out = append(out, r)
	}
	if group == "tier" {
		slices.SortStableFunc(out, func(a, b modelRow) int {
			return cmp.Or(cmp.Compare(tierPosition(a.Tier), tierPosition(b.Tier)),
				cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.ModelID, b.ModelID),
				cmp.Compare(modelRowSurface(a), modelRowSurface(b)), cmp.Compare(a.Profile, b.Profile))
		})
	}
	return out
}

func tierPosition(tier route.Tier) int {
	order := []route.Tier{route.TierFast, route.TierStandard, route.TierDeep, route.TierFrontier}
	if i := slices.Index(order, tier); i >= 0 {
		return i
	}
	return len(order)
}

func formatModelTiers(w io.Writer, rows []modelRow) {
	t := ansi.Table{Columns: []string{"TIER", "PROVIDER", "MODEL", "SURFACE", "PROFILES"}, Theme: ansi.ThemeFor(w)}
	for i := 0; i < len(rows); {
		r, profiles, next := rows[i], []string{}, i
		for next < len(rows) && sameTierModel(r, rows[next]) {
			name := string(rows[next].Profile)
			if !rows[next].Fresh {
				name += " (stale)"
			}
			if !slices.Contains(profiles, name) {
				profiles = append(profiles, name)
			}
			next++
		}
		t.Rows = append(t.Rows, []string{cmp.Or(string(r.Tier), "unclassified"), string(r.Provider),
			string(r.ModelID), modelRowSurface(r), strings.Join(profiles, ", ")})
		i = next
	}
	verb.WriteLine(w, t.Render())
	fmt.Fprintln(w, t.Theme.Dim("Catalog tiers; listed ready chat models. Inference availability depends on principal, grants and quota."))
}

func sameTierModel(a, b modelRow) bool {
	return a.Tier == b.Tier && a.Provider == b.Provider && a.ModelID == b.ModelID &&
		modelRowSurface(a) == modelRowSurface(b)
}

func extraDatabricksModelRows() []models.ModelMeta {
	return []models.ModelMeta{
		{ID: "claude-opus-4-8", Family: "claude", Tier: route.TierDeep, Wire: route.WireAnthropic, ContextWindow: 1000000, MaxOutput: 128000, Reasoning: true, Thinking: route.ThinkingAdaptive},
		{ID: "claude-opus-4-7", Family: "claude", Tier: route.TierDeep, Wire: route.WireAnthropic, ContextWindow: 1000000, MaxOutput: 128000, Reasoning: true, Thinking: route.ThinkingAdaptive},
		{ID: "gpt-6-sol", Family: "gpt", Tier: route.TierDeep, Wire: route.WireResponses, ContextWindow: 1050000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-6-luna", Family: "gpt", Tier: route.TierDeep, Wire: route.WireResponses, ContextWindow: 1050000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-5-pro", Family: "gpt", Tier: route.TierDeep, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "glm-5-4", Family: "glm", Tier: route.TierDeep, Wire: route.WireOpenAI, ContextWindow: 1048576, MaxOutput: 131072, Reasoning: true},
		{ID: "claude-sonnet-4-6", Family: "claude", Tier: route.TierStandard, Wire: route.WireAnthropic, ContextWindow: 1000000, MaxOutput: 64000, Reasoning: true, Thinking: route.ThinkingAdaptive},
		{ID: "gemini-3-7-flash", Family: "gemini", Tier: route.TierStandard, Wire: route.WireGemini, ContextWindow: 1048576, Reasoning: true},
		{ID: "gemini-3-6-flash", Family: "gemini", Tier: route.TierStandard, Wire: route.WireGemini, ContextWindow: 1048576, Reasoning: true},
		{ID: "gpt-5-6-sol", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-6-luna", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-6-terra", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-5", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-4", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-oss-120b", Family: "gpt", Tier: route.TierStandard, Wire: route.WireOpenAI, MaxOutput: 32768, Reasoning: true, NoStore: true},
		{ID: "gemini-3-5-flash", Family: "gemini", Tier: route.TierFast, Wire: route.WireGemini, ContextWindow: 1048576, Reasoning: true},
		{ID: "gemini-3-1-flash-lite", Family: "gemini", Tier: route.TierFast, Wire: route.WireGemini, ContextWindow: 1048576},
		{ID: "glm-5-3-flash", Family: "glm", Tier: route.TierFast, Wire: route.WireOpenAI, ContextWindow: 1048576, MaxOutput: 65536, Reasoning: true},
		{ID: "gpt-5-4-mini", Family: "gpt", Tier: route.TierFast, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-4-nano", Family: "gpt", Tier: route.TierFast, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 64000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-mini", Family: "gpt", Tier: route.TierFast, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 64000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-5-nano", Family: "gpt", Tier: route.TierFast, Wire: route.WireResponses, ContextWindow: 400000, MaxOutput: 64000, Reasoning: true, MinEffort: route.EffortLow},
	}
}
