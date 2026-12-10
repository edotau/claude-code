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
	"github.com/edotau/claude-code/internal/store/reachdb"
)

// pickModel is one model the picker may list: its catalog id and the id the route serves it as.
type pickModel struct{ plain, served route.ModelID }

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
	case route.ProviderAnthropic:
		kept = anthropicPicks(r.Login)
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
		return string(m.served) == shown || string(m.plain) == shown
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

// databricksPicks lists the Claude models with an ok serving row on a profile of the session's cells, two versions
// per line, under the id each row is served as.
func databricksPicks(ctx context.Context, cells []reach.CellID) ([]pickModel, error) {
	db, err := reachdb.OpenReadOnly(ctx, filepath.Join(paths.StateDir(), "providers", "reach.db"))
	if err != nil {
		return nil, fmt.Errorf("model list: no verified profiles (%w); run claude-code gateway models --discover", err)
	}
	defer func() { _ = db.Close() }()
	checks, err := db.Verified(ctx)
	if err != nil {
		return nil, err
	}
	profiles := cellProfiles(cells)
	var picks []pickModel
	for _, c := range checks {
		c := c.Cell
		if c.Provider == route.ProviderDatabricks && c.Group == reach.GroupServing && isClaudeID(string(c.Model)) &&
			slices.Contains(profiles, c.Profile) && !slices.ContainsFunc(picks, func(m pickModel) bool { return m.plain == c.Model }) {
			picks = append(picks, pickModel{c.Model, servedOf(checks, c.Model)})
		}
	}
	return newestPicks(picks), nil
}

// servedOf is the id a verified row serves model as; rows of one provider agree, so the first one stands.
func servedOf(checks []reach.Check, model route.ModelID) route.ModelID {
	for _, c := range checks {
		if c.Cell.Model == model && c.Served != "" {
			return c.Served
		}
	}
	return model
}

// anthropicPicks lists the Claude models in the login's cached listing, two versions per line; a login with no
// listing has none, since nothing proves what it serves.
func anthropicPicks(login route.LoginID) []pickModel {
	entry, ok := inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0).
		Entry(string(login))
	if !ok || len(entry.Models) == 0 {
		return nil
	}
	var picks []pickModel
	for _, m := range entry.Models {
		if isClaudeID(string(m.ID)) && !slices.ContainsFunc(picks, func(p pickModel) bool { return p.plain == m.ID }) {
			picks = append(picks, pickModel{m.ID, cmp.Or(m.Served, m.ID)})
		}
	}
	return newestPicks(picks)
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
