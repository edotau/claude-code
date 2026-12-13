package gateway

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// pickModel is one model the picker may list: catalog id, route-served id, and whether AI Gateway serves it.
type pickModel struct {
	plain, served route.ModelID
	gateway       bool
}

// availableModels is the list Claude Code's picker is limited to (settings "availableModels"), or nil when the
// route's provider has none. It always carries the launch's own CLI argument, and refuses a Claude model of the
// route that the list leaves out, since Claude Code would otherwise switch to its default model without stopping.
func availableModels(ctx context.Context, t *launch.Target) ([]string, error) {
	r := t.Route
	var kept []pickModel
	switch r.Provider {
	case route.ProviderDatabricks:
		var err error
		if kept, err = databricksPicks(ctx, t.Cells); err != nil {
			return nil, err
		}
	case route.ProviderAIGateway:
		var err error
		if kept, err = aiGatewayPicks(ctx, t.Cells); err != nil {
			return nil, err
		}
	case route.ProviderAnthropic:
		var err error
		if kept, err = anthropicPicks(r.Login); err != nil {
			return nil, err
		}
	default:
		return nil, nil // no other provider's list is known to Claude Code's picker
	}
	if len(kept) == 0 {
		return nil, nil
	}
	list := make([]string, len(kept))
	for i, m := range kept {
		list[i] = string(m.served)
	}
	if shown := r.DisplayModel(); isClaudeID(shown) && !slices.ContainsFunc(kept, func(m pickModel) bool {
		return string(m.served) == shown || string(m.plain) == shown ||
			(m.gateway && "system.ai."+string(m.plain) == shown)
	}) {
		return nil, fmt.Errorf("model %s is not in the list this session may use on %s; allowed: %s",
			shown, r.Login, strings.Join(list, ", "))
	}
	if arg := r.CLIArg(); !slices.Contains(list, arg) {
		list = append(list, arg)
	}
	return list, nil
}

func isClaudeID(id string) bool { return strings.Contains(strings.ToLower(id), "claude") }

// databricksPicks lists the Claude models with an ok row, serving or gateway, on a profile of the session's cells,
// two versions per line, under the id each row is served as (a gateway model as system.ai.<id>).
func databricksPicks(ctx context.Context, cells []reach.CellID) ([]pickModel, error) {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil, fmt.Errorf("model list: %w", err)
	}
	checks := rows.checks
	profiles := cellProfiles(cells)
	var picks []pickModel
	for _, c := range checks {
		c := c.Cell
		if prof, ok := rowProfile(c); ok && isClaudeID(string(c.Model)) && // serving and gateway rows alike
			slices.Contains(profiles, prof) && !slices.ContainsFunc(picks, func(m pickModel) bool { return m.plain == c.Model }) {
			served, gw := servedOf(checks, profiles, c.Model)
			picks = append(picks, pickModel{plain: c.Model, served: served, gateway: gw})
		}
	}
	return newestPicks(picks), nil
}

// rowProfile is the workspace profile a verified row counts for: its own, or a legacy gw-* row's source profile.
func rowProfile(cell reach.Cell) (route.ProfileID, bool) {
	switch {
	case cell.Provider == route.ProviderDatabricks:
		return cell.Profile, true
	case cell.Provider == route.ProviderAIGateway && (cell.Group == "" || cell.Group == reach.GroupGateway):
		return registry.AIGatewaySourceProfile(cell.Profile)
	}
	return "", false
}

// servedOf is the id the session's profiles serve model as: serving-endpoints wins when verified, else gateway.
func servedOf(checks []reach.Check, profiles []route.ProfileID, model route.ModelID) (served route.ModelID, gateway bool) {
	var fallback route.ModelID
	for _, c := range checks {
		prof, ok := rowProfile(c.Cell)
		if !ok || c.Cell.Model != model || c.Served == "" || !slices.Contains(profiles, prof) {
			continue
		}
		if c.Cell.Group == reach.GroupGateway || c.Cell.Provider == route.ProviderAIGateway {
			gateway = true
			if fallback == "" {
				fallback = c.Served
			}
			continue
		}
		if served == "" {
			served = c.Served
		}
	}
	return cmp.Or(served, fallback, model), gateway
}

// aiGatewayPicks lists the verified AI Gateway Claude models for the session's gw-* profiles.
func aiGatewayPicks(ctx context.Context, cells []reach.CellID) ([]pickModel, error) {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil, fmt.Errorf("model list: %w", err)
	}
	profiles := cellProfiles(cells)
	var picks []pickModel
	for _, c := range rows.checks {
		cell := c.Cell
		if !isClaudeID(string(cell.Model)) || slices.ContainsFunc(picks, func(m pickModel) bool { return m.plain == cell.Model }) {
			continue
		}
		if matchesAIGatewayProfile(cell, profiles) {
			picks = append(picks, pickModel{
				plain: cell.Model, served: cmp.Or(c.Served, route.ModelID(gatewayServedPrefix)+cell.Model), gateway: true,
			})
		}
	}
	return newestPicks(picks), nil
}

func matchesAIGatewayProfile(cell reach.Cell, profiles []route.ProfileID) bool {
	prof, ok := aiGatewayCellProfile(cell)
	return ok && slices.Contains(profiles, prof)
}

// anthropicPicks lists the Claude models in the login's cached listing, two versions per line; a login with no
// listing is refused so launches never proceed without a verified model list (D3).
func anthropicPicks(login route.LoginID) ([]pickModel, error) {
	entry, ok := inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0).
		Entry(string(login))
	if !ok || len(entry.Models) == 0 {
		return nil, fmt.Errorf("no cached model listing for %s; run claude-code gateway models --provider anthropic", login)
	}
	var picks []pickModel
	for _, m := range entry.Models {
		if isClaudeID(string(m.ID)) && !slices.ContainsFunc(picks, func(p pickModel) bool { return p.plain == m.ID }) {
			picks = append(picks, pickModel{plain: m.ID, served: cmp.Or(m.Served, m.ID)})
		}
	}
	return newestPicks(picks), nil
}

// newestPicks keeps two versions of each model line, in the input order.
func newestPicks(picks []pickModel) []pickModel {
	ids := make([]route.ModelID, len(picks))
	for i, p := range picks {
		ids[i] = p.plain
	}
	keep := inventory.KeepNewest(ids, 2)
	var out []pickModel
	for _, p := range picks {
		if slices.Contains(keep, p.plain) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b pickModel) int { return cmp.Compare(a.served, b.served) })
	return out
}
