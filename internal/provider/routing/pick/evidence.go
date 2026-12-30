package pick

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Evidence holds bounded transport observations, never answer-quality judgments.
type Evidence struct {
	Warm    map[route.Runner]bool
	history map[transport]observations
	count   int
}

type transport struct {
	agent    route.AgentID
	provider route.ProviderID
	profile  route.ProfileID
	auth     string
	surface  route.Surface
	model    route.ModelID
	wire     route.Wire
	runner   route.Runner
	tier     route.Tier
	effort   route.Effort
}

type observations struct {
	firstToken          []int64
	cachePercent        []int64
	successes, failures int
}

func transportOf(r route.Resolved) transport {
	return transport{r.Agent, r.Provider, r.Profile, r.PrincipalAuth(), r.Surface, r.Model, r.Wire, r.Runner, r.Tier, r.Effort}
}

// Observe accepts at most 24 recent exact-route observations, supplied newest first.
func (e *Evidence) Observe(d subagents.Dispatch, now time.Time) {
	if age := now.Sub(d.Time); age < 0 || age >= 24*time.Hour || e.count >= 24 {
		return
	}
	o := e.history[transportOf(d.Route)]
	switch d.Status {
	case status.DispatchOK:
		if d.Evidence.Terminal != "confirmed" || d.Evidence.SilentNoOp {
			return
		}
		o.successes++
		if d.FirstTokenMS > 0 {
			o.firstToken = append(o.firstToken, d.FirstTokenMS)
			slices.Sort(o.firstToken)
		}
		u := d.Answered
		if u.IsZero() {
			u = d.Usage
		}
		input := float64(u.InputTokens) + float64(u.CacheReadTokens) + float64(u.CacheWriteTokens)
		if input > 0 && u.InputTokens >= 0 && u.CacheReadTokens >= 0 && u.CacheWriteTokens >= 0 {
			o.cachePercent = append(o.cachePercent, int64(100*float64(u.CacheReadTokens)/input))
			slices.Sort(o.cachePercent)
		}
	case status.DispatchFailed:
		if d.ErrorKind != status.ErrTransient && d.ErrorKind != status.ErrTimeout {
			return
		}
		o.failures++
	default:
		return
	}
	if e.history == nil {
		e.history = make(map[transport]observations)
	}
	e.history[transportOf(d.Route)] = o
	e.count++
}

type preference struct {
	pressure, failures, capability, warm, timed, used int
	medianMS, cachePercent                            int64
}

func (p *planner) preference(c candidate) preference {
	e := c.entry
	r := p.resolve(c, p.ask.Tier)
	o := p.in.Evidence.history[transportOf(r)]
	pref := preference{}
	if p.recentPressure(e) {
		pref.pressure = 1
	}
	if o.failures > 0 {
		pref.failures = 100 * o.failures / (o.successes + o.failures)
	}
	if r.Effort == route.EffortHigh || r.Effort == route.EffortXHigh {
		if meta, ok := p.in.Catalog.Lookup(e.Model); ok && meta.Reasoning {
			pref.capability = -1
		}
	}
	if p.in.Evidence.Warm[e.Runner] && e.Exposure == reach.ExposureProxy {
		pref.warm = -1
	}
	pref.timed, pref.medianMS = sampledMedian(o.firstToken)
	pref.used, pref.cachePercent = sampledMedian(o.cachePercent)
	return pref
}

func (p *planner) recentPressure(e reach.ReachEntry) bool {
	login, auth, surface := e.Provider.Login(e.Profile), p.entryAuth(e), p.entrySurface(e)
	if p.quota.RecentlyHeld(login, auth, surface, e.Model, p.in.Now) {
		return true
	}
	alts, n := dbxPrefixedModelsArray(e.Provider, surface, e.Model)
	for i := range n {
		if p.quota.RecentlyHeld(login, auth, surface, alts[i], p.in.Now) {
			return true
		}
	}
	return false
}

func sampledMedian(values []int64) (int, int64) {
	n := len(values)
	if n < 2 {
		return 0, 0
	}
	mid := values[n/2]
	if n%2 == 0 {
		lo := values[n/2-1]
		mid = lo + (mid-lo)/2
	}
	return n, mid
}

func (a preference) compare(b preference) int {
	return cmp.Or(a.pressure-b.pressure, a.failures-b.failures, a.capability-b.capability,
		min(1, b.timed)-min(1, a.timed), cmp.Compare(a.medianMS, b.medianMS),
		cmp.Compare(b.cachePercent, a.cachePercent), a.warm-b.warm)
}

func (a preference) reason() string {
	var reason string
	if a.pressure != 0 {
		reason += "; recently held"
	}
	if a.failures != 0 {
		reason += fmt.Sprintf("; transport failures %d%%", a.failures)
	}
	if a.capability != 0 {
		reason += "; supports reasoning"
	}
	if a.timed != 0 {
		reason += fmt.Sprintf("; median first token %dms (n=%d)", a.medianMS, a.timed)
	}
	if a.used != 0 {
		reason += fmt.Sprintf("; median input cache %d%% (n=%d)", a.cachePercent, a.used)
	}
	if a.warm != 0 {
		reason += "; compatible idle runner"
	}
	return reason
}
