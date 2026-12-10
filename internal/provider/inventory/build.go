package inventory

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// inventorySchema is the version stamped on every built Inventory.
const inventorySchema = 1

// defaultNearest is how many suggestions NearestModels returns when the caller passes no positive limit.
const defaultNearest = 5

// CellSpec is one candidate agent × login × wire × runner cell with the models it may carry.
type CellSpec struct {
	Agent         route.AgentID
	Provider      route.ProviderID
	Profile       route.ProfileID
	Login         route.LoginID
	Wire          route.Wire
	Runner        route.Runner
	Direct        bool
	Models        []route.ModelID
	RequireServed bool
	// RequireVerified keeps only models in Verified; Verified is plain data read from the reach store by the caller.
	RequireVerified bool
	Verified        map[route.ModelID]bool
}

// NotVerifiedReason is the skip reason for a model with no ok row in the reach store.
const NotVerifiedReason = "not verified: run claude-code gateway models --discover"

// loginOf returns the cell's login, deriving it from provider and profile when Login is empty.
func (c CellSpec) loginOf() route.LoginID {
	if c.Login != "" {
		return c.Login
	}
	return c.Provider.Login(c.Profile)
}

// Build derives the closed inventory with no I/O; every skipped cell or model gets an explicit UnavailableReason.
func Build(
	now time.Time,
	logins map[route.LoginID]reach.LoginState,
	served map[route.LoginID][]reach.ServedModel,
	cells []CellSpec,
) reach.Inventory {
	inv := reach.Inventory{
		Schema:      inventorySchema,
		GeneratedAt: now.UTC(),
		Logins:      maps.Clone(logins),
		Served:      maps.Clone(served),
		Entries:     []reach.ReachEntry{},
	}
	for _, cell := range cells {
		buildCell(&inv, now, logins, served, cell)
	}
	return inv
}

func buildCell(
	inv *reach.Inventory,
	now time.Time,
	logins map[route.LoginID]reach.LoginState,
	served map[route.LoginID][]reach.ServedModel,
	cell CellSpec,
) {
	login := cell.loginOf()
	if why := invalidCell(cell, login); why != "" {
		inv.Unavailable = append(inv.Unavailable, cellReason(cell, "", why))
		return
	}
	st, known := logins[login]
	if why := loginBlocked(st, known, now); why != "" {
		inv.Unavailable = append(inv.Unavailable, cellReason(cell, "", why))
		return
	}
	listing, listed := served[login]
	for _, model := range cell.Models {
		entry, why := buildEntry(cell, login, st, known, listing, listed, model, now)
		if why != "" {
			inv.Unavailable = append(inv.Unavailable, cellReason(cell, model, why))
			continue
		}
		inv.Entries = append(inv.Entries, entry)
	}
}

func buildEntry(
	cell CellSpec, login route.LoginID, st reach.LoginState, known bool,
	listing []reach.ServedModel, listed bool, model route.ModelID, now time.Time,
) (reach.ReachEntry, string) {
	if !model.Valid() {
		return reach.ReachEntry{}, "invalid model " + string(model)
	}
	if cell.RequireVerified && !cell.Verified[model] {
		return reach.ReachEntry{}, NotVerifiedReason
	}
	servedOK, why := servedCheck(cell, listing, listed, model)
	if why != "" {
		return reach.ReachEntry{}, why
	}
	if ok, why := IsRouteHealthy(st, login.Route(cell.Agent, model), model, now); !ok {
		return reach.ReachEntry{}, why
	}
	return reach.ReachEntry{
		Agent:    cell.Agent,
		Provider: cell.Provider,
		Profile:  cell.Profile,
		Model:    model,
		Wire:     cell.Wire,
		Runner:   cell.Runner,
		Exposure: exposureFor(cell),
		Verified: cell.RequireVerified || known && st.Health == reach.HealthOK && servedOK,
	}, ""
}

// exposureFor labels direct cells real_credential and the rest proxy (M4 D3); the label never removes a cell.
func exposureFor(cell CellSpec) reach.Exposure {
	if cell.Direct {
		return reach.ExposureRealCredential
	}
	return reach.ExposureProxy
}

// invalidCell names the first malformed coordinate; Build never guesses a repaired value.
func invalidCell(cell CellSpec, login route.LoginID) string {
	switch {
	case !cell.Agent.Valid():
		return "invalid agent " + string(cell.Agent)
	case !cell.Provider.Valid() || !cell.Profile.Valid():
		return "invalid provider or profile " + string(cell.Provider) + "·" + string(cell.Profile)
	case login != cell.Provider.Login(cell.Profile):
		return "login " + string(login) + " does not match provider and profile"
	case !cell.Wire.Valid():
		return "invalid wire " + string(cell.Wire)
	case !cell.Runner.Valid():
		return "invalid runner " + string(cell.Runner)
	}
	return ""
}

// loginBlocked rejects logins whose recent health condemns the credential; unknown, absent or stale health stays in.
func loginBlocked(st reach.LoginState, known bool, now time.Time) string {
	if !known {
		return ""
	}
	if st.Condemns(now) || st.Health == reach.HealthUnconfigured {
		return "login " + string(st.Health)
	}
	if !st.ExpiresAt.IsZero() && !now.Before(st.ExpiresAt) {
		return "login expired at " + st.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return ""
}

// servedCheck reports whether a listing proves the model ready; a cold (absent) listing is unproven, not a miss.
func servedCheck(cell CellSpec, listing []reach.ServedModel, listed bool, model route.ModelID) (bool, string) {
	if !cell.RequireServed {
		return true, ""
	}
	if !listed {
		return false, ""
	}
	i := slices.IndexFunc(listing, func(m reach.ServedModel) bool {
		return servedMatches(cell.Provider, m.ID, model) || m.Served == model
	})
	if i < 0 {
		return false, "not_listed: " + string(model) + " is not served on " + string(cell.loginOf())
	}
	m := listing[i]
	switch {
	case m.Ready:
		return true, ""
	case m.State == "":
		return false, ""
	}
	return false, "not_ready: " + string(model) + " state " + m.State
}

func servedMatches(provider route.ProviderID, servedID, model route.ModelID) bool {
	if servedID == model {
		return true
	}
	if provider != route.ProviderDatabricks {
		return false
	}
	plain := strings.TrimPrefix(strings.TrimPrefix(string(servedID), "databricks-"), "system.ai.")
	return plain == string(model)
}

func cellReason(cell CellSpec, model route.ModelID, why string) reach.UnavailableReason {
	return reach.UnavailableReason{
		Agent:    cell.Agent,
		Provider: cell.Provider,
		Profile:  cell.Profile,
		Model:    model,
		Reason:   why,
	}
}

// NearestModels suggests inventory models close to target: substring matches first, then small edit distances.
func NearestModels(inv reach.Inventory, target route.ModelID, limit int) []route.ModelID {
	if limit <= 0 {
		limit = defaultNearest
	}
	want := strings.ToLower(string(target))
	if want == "" {
		return nil
	}
	type scored struct {
		id    route.ModelID
		score int
	}
	seen := make(map[route.ModelID]bool)
	var hits []scored
	for _, entry := range inv.Entries {
		if seen[entry.Model] {
			continue
		}
		seen[entry.Model] = true
		if score, ok := nearScore(want, strings.ToLower(string(entry.Model))); ok {
			hits = append(hits, scored{id: entry.Model, score: score})
		}
	}
	slices.SortFunc(hits, func(a, b scored) int {
		return cmp.Or(cmp.Compare(a.score, b.score), strings.Compare(string(a.id), string(b.id)))
	})
	out := make([]route.ModelID, 0, min(limit, len(hits)))
	for _, hit := range hits[:min(limit, len(hits))] {
		out = append(out, hit.id)
	}
	return out
}

// nearScore ranks a candidate; substring matches score by length gap, others by edit distance within a bound.
func nearScore(want, have string) (int, bool) {
	if strings.Contains(have, want) || strings.Contains(want, have) {
		return abs(len(have) - len(want)), true
	}
	dist := editDistance(want, have)
	bound := max(3, len([]rune(want))/3)
	if dist > bound {
		return 0, false
	}
	return 1000 + dist, true
}

// editDistance is the Levenshtein distance over runes using two rolling rows.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
