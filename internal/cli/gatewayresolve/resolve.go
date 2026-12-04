// Package resolve computes `claude-code gateway resolve`: first-hop routes, per-profile rows and the pool table.
package resolve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

// ProfileRow is one profile's outcome for --all-profiles, carrying the unified typed Key, Wire, State, and Valid.
type ProfileRow struct {
	catalog.Key
	Wire   string            `json:"wire"`
	State  catalog.State     `json:"state"`
	Valid  bool              `json:"valid"`
	Pass   bool              `json:"pass"`
	Reason string            `json:"reason,omitempty"`
	Route  *agent.ModelRoute `json:"route,omitempty"`
}

// googleQuotaCheck is the agy /usage seam; tests assert a non-Google route never calls it.
var googleQuotaCheck = gemini.Check

// WithGoogleQuota notes a Google route's pool percent and hold, warning on warnTo; a failed read never fails resolve.
func WithGoogleQuota(ctx context.Context, r agent.ModelRoute, warnTo io.Writer) agent.ModelRoute {
	if !router.PerModelQuota(r.Account) {
		return r
	}
	q, err := googleQuotaCheck(ctx, r.Model, time.Now())
	note := q.Note()
	switch {
	case err != nil:
		note = "usage unavailable"
	case q.HoldErr != nil:
		note += "; hold not saved"
	}
	r.Note = strings.Join(slices.DeleteFunc([]string{r.Note, note}, func(s string) bool { return s == "" }), "; ")
	if w := q.Warning(); w != "" {
		fmt.Fprintln(warnTo, w)
	}
	return r
}

// GoogleLabelWarning prints a gemini dispatch's low-quota warning to w; a route that cannot resolve prints nothing.
func GoogleLabelWarning(ctx context.Context, w io.Writer, name, model, profile, task string) {
	q, err := QueryForRoute(ctx, name, model, route.Route{Profile: profile}, "")
	if err != nil {
		return
	}
	reg, err := providers.Load()
	if err != nil {
		return
	}
	if r, _, err := FirstHop(ctx, reg, q, task); err == nil {
		WithGoogleQuota(ctx, r, w)
	}
}

// runQuery is a seam: tests stub it so resolve never reads the live route table.
var runQuery = agent.RunQuery

// FirstHop resolves q as the run's first hop does: an untyped external agent takes the ladder, like the label.
func FirstHop(ctx context.Context, reg *providers.Registry, q agent.ModelQuery, task string,
) (agent.ModelRoute, *agent.AutoChoice, error) {
	ctx = agent.PeekContext(ctx)
	hop, note, err := runQuery(ctx, reg, q, agent.HopAlias(task, router.RuleClassifier{}.Alias))
	if err != nil {
		return agent.ModelRoute{}, nil, err
	}
	r, choice, err := agent.ExplainRun(reg, agent.QueryFor(ctx, hop), time.Now())
	r.Note = strings.Join(slices.DeleteFunc([]string{note, r.Note}, func(s string) bool { return s == "" }), "; ")
	return r, choice, err
}

// QueryForRoute resolves explicit --provider/--profile flags with --overlay; conflicting routes error.
func QueryForRoute(ctx context.Context, name, model string, flagRoute route.Route, overlay string) (agent.ModelQuery, error) {
	o, err := agentconfig.LoadOverlayContext(ctx, overlay, os.Stdin)
	if err != nil {
		return agent.ModelQuery{}, err
	}
	rt := o.Route()
	if !flagRoute.IsZero() {
		typed := flagRoute
		if typed.Profile != "" && typed.Profile != agent.AutoModel {
			reg, err := providers.Load()
			if err != nil {
				return agent.ModelQuery{}, err
			}
			if _, err := reg.Get(typed.Profile); err != nil {
				return agent.ModelQuery{}, err
			}
			typed.Provider = reg.Row(typed.Profile).Provider
		} else if typed.Provider == "" {
			typed.Provider = providers.GroupDatabricks
		}
		if !rt.IsZero() && rt != typed {
			return agent.ModelQuery{}, errors.New("--profile route conflicts with --overlay route")
		}
		rt = typed
	}
	return agent.QueryFor(ctx, agent.ModelQuery{Agent: name, Model: cmp.Or(model, o.Model), Route: rt, Profile: rt.Profile,
		Provider: rt.Provider, Account: rt.Account, Identity: rt.Identity, Effort: o.Effort, Fallback: o.Fallback}), nil
}

// All resolves q on every profile, optionally live-checking each that resolved.
func All(ctx context.Context, reg *providers.Registry, q agent.ModelQuery, live bool) []ProfileRow {
	q = agent.QueryFor(agent.PeekContext(ctx), q)
	var rows []ProfileRow
	for _, p := range allRows(reg) {
		rows = append(rows, resolveProfileRow(ctx, reg, p, q, live))
	}
	return rows
}

func resolveProfileRow(ctx context.Context, reg *providers.Registry, p *providers.Provider, q agent.ModelQuery, live bool) ProfileRow {
	q.Route = route.Route{Provider: p.Provider, Profile: p.Name}
	q.Profile, q.Provider, q.Account, q.Identity = p.Name, p.Provider, "", ""
	row := ProfileRow{
		Provider: p.Provider, Profile: p.Name, Host: p.EndpointHost(), ModelID: q.Model,
		State: catalog.StateUnknown,
	}
	r, err := agent.ResolveRun(reg, q, time.Now())
	if err != nil {
		row.Reason = strings.TrimPrefix(err.Error(), agent.ErrModelRoute.Error()+": ")
		return row
	}
	row.ModelID, row.Wire, row.Route, row.Pass = r.Model, r.Dialect, &r, true
	row.State = routeState(p, r)
	applyRowChecks(ctx, p, r, live, &row)
	row.Valid = row.Pass && row.Wire != "" && row.State != catalog.StateNotReady && row.State != catalog.StateUnlisted
	return row
}

func applyRowChecks(ctx context.Context, p *providers.Provider, r agent.ModelRoute, live bool, row *ProfileRow) {
	if live {
		if why := liveCheck(ctx, p, r); why != "" {
			row.Pass, row.Reason, row.State = false, why, liveFailState(why, row.State)
		} else if p.Preset == providers.PresetDatabricks {
			row.State = catalog.StateReady
		}
		return
	}
	if r.Served == agent.ServedNo {
		row.Pass, row.Reason, row.State = false, r.Model+" is not listed", catalog.StateUnlisted
	} // an unverified route says so on its own line: Line prints served: unverified
}

func liveFailState(why string, cur catalog.State) catalog.State {
	switch {
	case strings.Contains(why, "not listed"):
		return catalog.StateUnlisted
	case strings.Contains(why, "not READY"):
		return catalog.StateNotReady
	default:
		return cur
	}
}

func routeState(p *providers.Provider, r agent.ModelRoute) catalog.State {
	switch r.Served {
	case agent.ServedNo:
		return catalog.StateUnlisted
	case "":
		if p.Preset == providers.PresetDatabricks {
			return catalog.StateReady
		}
		return catalog.StateUnknown
	default:
		return catalog.StateUnknown
	}
}

// allRows lists every registry row grouped by provider type, each in declared order.
func allRows(reg *providers.Registry) []*providers.Provider {
	var types []string
	for _, n := range reg.Names() {
		if t := reg.Providers[n].Provider; !slices.Contains(types, t) {
			types = append(types, t)
		}
	}
	var out []*providers.Provider
	for _, t := range types {
		for _, n := range reg.ProfilesOf(t) {
			out = append(out, reg.Providers[n])
		}
	}
	return out
}

// liveCheck is "" when p's credential mints headless, its listing is fresh and holds the model READY.
func liveCheck(ctx context.Context, p *providers.Provider, r agent.ModelRoute) string {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if _, err := providers.Credential(ctx, p); err != nil && !errors.Is(err, providers.ErrPassthrough) {
		return "credential: " + textutil.FirstLine(err.Error())
	}
	if p.Preset != providers.PresetDatabricks {
		return ""
	}
	now := time.Now()
	if msg := refreshServed(ctx, p, now); msg != "" {
		return msg
	}
	switch listed, ready, fresh := router.ServedListed(p, r.Model, now); {
	case !fresh:
		return "listing still stale after refresh"
	case !listed:
		return r.Model + " is not listed"
	case !ready:
		return r.Model + " endpoint is not READY"
	}
	return ""
}

// refreshServed is "" when p's served listing is fresh, or was refreshed and saved.
func refreshServed(ctx context.Context, p *providers.Provider, now time.Time) string {
	if _, ok := served.FreshSharedHost(p.Name, p.EndpointHost(), now); ok {
		return ""
	}
	if err := catalog.Warm(ctx, p); err != nil {
		return "listing refresh: " + textutil.FirstLine(err.Error())
	}
	return ""
}
