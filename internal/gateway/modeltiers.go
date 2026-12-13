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
