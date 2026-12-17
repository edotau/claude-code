package pick

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
)

func evidenceInput(t *testing.T) Input {
	t.Helper()
	in := Input{Catalog: dbxCatalog(t), Table: dbxTable(t, "databricks"),
		Now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC), Evidence: &Evidence{},
		Overlay: route.Overlay{Agent: route.AgentOpencode, Pool: route.PoolDatabricks, Tier: route.TierStandard}}
	for _, model := range []route.ModelID{"claude-sonnet-5-5", "gpt-6-1-sol"} {
		meta, _ := in.Catalog.Lookup(model)
		for _, runner := range []route.Runner{route.RunnerServe, route.RunnerPi} {
			in.Inventory.Entries = append(in.Inventory.Entries, reach.ReachEntry{
				Agent: route.AgentOpencode, Provider: route.ProviderDatabricks, Profile: "dev", Auth: reach.AuthM2M,
				Surface: route.SurfaceServing, Model: model, Wire: meta.Wire, Runner: runner,
				Exposure: reach.ExposureProxy, Verified: true,
			})
		}
	}
	return in
}

func observation(in Input, index int, ms int64) subagents.Dispatch {
	p := newPlanner(in)
	return subagents.Dispatch{Time: in.Now.Add(-time.Hour), Status: status.DispatchOK,
		Route:        p.resolve(candidate{entry: in.Inventory.Entries[index]}, route.TierStandard),
		FirstTokenMS: ms, Evidence: subagents.ExecutionEvidence{Schema: 1, Terminal: "confirmed"}}
}

func observeTwice(in Input, d subagents.Dispatch) {
	in.Evidence.Observe(d, in.Now)
	in.Evidence.Observe(d, in.Now)
}

func evidenceLead(t *testing.T, in Input) route.Hop {
	t.Helper()
	plan, err := Plan(in)
	if err != nil || len(plan.Hops) == 0 {
		t.Fatalf("Plan = %+v, %v", plan, err)
	}
	return plan.Hops[0]
}

func TestEvidenceMissingStaleAndUnconfirmed(t *testing.T) {
	for _, name := range []string{"missing", "stale", "future", "terminal", "noop", "one sample"} {
		t.Run(name, func(t *testing.T) {
			in := evidenceInput(t)
			d := observation(in, 3, 10)
			switch name {
			case "missing":
				in.Evidence = nil
			case "stale":
				d.Time = in.Now.Add(-24 * time.Hour)
			case "future":
				d.Time = in.Now.Add(time.Second)
			case "terminal":
				d.Evidence.Terminal = ""
			case "noop":
				d.Evidence.SilentNoOp = true
			}
			if in.Evidence != nil {
				in.Evidence.Observe(d, in.Now)
				if name != "one sample" {
					in.Evidence.Observe(d, in.Now)
				}
			}
			if got := evidenceLead(t, in).Route; got.Model != "claude-sonnet-5-5" || got.Runner != route.RunnerServe {
				t.Fatalf("unusable evidence changed default: %+v", got)
			}
		})
	}
}

func TestEvidenceLatencyUsageAndFailureRanking(t *testing.T) {
	for _, signal := range []string{"latency", "usage", "failure", "warm"} {
		t.Run(signal, func(t *testing.T) {
			in := evidenceInput(t)
			a, b := observation(in, 0, 500), observation(in, 3, 100)
			switch signal {
			case "usage":
				b.FirstTokenMS = a.FirstTokenMS
				a.Answered, b.Answered = meter.Usage{InputTokens: 100}, meter.Usage{InputTokens: 10, CacheReadTokens: 90}
			case "failure":
				a.Status, a.ErrorKind = status.DispatchFailed, status.ErrTimeout
			case "warm":
				in.Evidence.Warm = map[route.Runner]bool{route.RunnerPi: true}
				a.FirstTokenMS, b.FirstTokenMS = 0, 0
			}
			observeTwice(in, a)
			observeTwice(in, b)
			got := evidenceLead(t, in)
			if got.Route.Runner != route.RunnerPi || signal != "warm" && got.Route.Model != b.Route.Model {
				t.Fatalf("%s did not change selection: %+v", signal, got)
			}
			if !strings.Contains(got.Reason, "; ") {
				t.Fatalf("no ranking explanation: %+v", got)
			}
		})
	}
}

func TestEvidenceExactCoordinates(t *testing.T) {
	for _, field := range []string{"agent", "provider", "profile", "auth", "surface", "wire", "runner", "tier", "effort"} {
		t.Run(field, func(t *testing.T) {
			in := evidenceInput(t)
			d := observation(in, 3, 10)
			switch field {
			case "agent":
				d.Route.Agent = route.AgentClaude
			case "provider":
				d.Route.Provider = route.ProviderOpenAI
			case "profile":
				d.Route.Profile = "qa"
			case "auth":
				d.Route.Auth = string(reach.AuthOAuth)
			case "surface":
				d.Route.Surface = route.SurfaceGateway
			case "wire":
				d.Route.Wire = route.WireOpenAI
			case "runner":
				d.Route.Runner = route.RunnerCLI
			case "tier":
				d.Route.Tier = route.TierDeep
			case "effort":
				d.Route.Effort = route.EffortHigh
			}
			observeTwice(in, d)
			if got := evidenceLead(t, in).Route; got.Model != "claude-sonnet-5-5" {
				t.Fatalf("%s evidence leaked: %+v", field, got)
			}
		})
	}
}

func TestEvidencePreservesExplicitPinsAndPool(t *testing.T) {
	in := evidenceInput(t)
	observeTwice(in, observation(in, 3, 1))
	in.Overlay.Model, in.Overlay.Profile = "claude-sonnet-5-5", "dev"
	in.Overlay.Runner, in.Overlay.Surface = route.RunnerServe, route.SurfaceServing
	in.Overlay.Fallback = route.FallbackPool
	other := in.Inventory.Entries[3]
	other.Profile, other.Surface = "qa", route.SurfaceGateway
	in.Inventory.Entries = append(in.Inventory.Entries, other)
	plan, err := Plan(in)
	if err != nil || len(plan.Hops) != 1 {
		t.Fatalf("pinned plan = %+v, %v", plan, err)
	}
	got := plan.Hops[0].Route
	if got.Model != in.Overlay.Model || got.Profile != in.Overlay.Profile ||
		got.Surface != in.Overlay.Surface || got.Runner != in.Overlay.Runner {
		t.Fatalf("pins changed: %+v", got)
	}
	in.Overlay = route.Overlay{Agent: route.AgentOpencode}
	if got := evidenceLead(t, in).Route; got.Model != "claude-sonnet-5-5" || got.Runner != route.RunnerServe {
		t.Fatalf("agent pin changed: %+v", got)
	}
}

func TestEvidenceQuotaAndBound(t *testing.T) {
	in := evidenceInput(t)
	in.Quota, _ = quota.NewTracker("")
	d := observation(in, 3, 1)
	for range 100 {
		in.Evidence.Observe(d, in.Now)
	}
	if in.Evidence.count != 24 || len(in.Evidence.history[transportOf(d.Route)].firstToken) != 24 {
		t.Fatal("observation snapshot was not bounded")
	}
	if err := in.Quota.RecordQuotaExhausted(d.Route.Login, d.Route.Model, in.Now.Add(time.Minute), in.Now); err != nil {
		t.Fatal(err)
	}
	if got := evidenceLead(t, in).Route; got.Model == d.Route.Model {
		t.Fatalf("fast evidence bypassed quota: %+v", got)
	}
}

func TestEvidenceAutoRunnerKeepsAgentModelPin(t *testing.T) {
	in := evidenceInput(t)
	in.Overlay = route.Overlay{Agent: route.AgentOpencode, Runner: route.RunnerAuto, Tier: ""}
	observeTwice(in, observation(in, 1, 200))
	observeTwice(in, observation(in, 3, 10))
	got := evidenceLead(t, in).Route
	if got.Model != "claude-sonnet-5-5" || got.Runner != route.RunnerPi {
		t.Fatalf("auto runner failed to preserve model pin: %+v", got)
	}
}

func TestEvidenceDoesNotAdmitOutsidePolicy(t *testing.T) {
	in := evidenceInput(t)
	other := in.Inventory.Entries[0]
	other.Provider = route.ProviderAnthropic
	in.Inventory.Entries = append(in.Inventory.Entries, other)
	observeTwice(in, observation(in, 4, 1))
	other.Provider, other.Model = route.ProviderDatabricks, "claude-opus-5-5"
	in.Inventory.Entries = append(in.Inventory.Entries, other)
	observeTwice(in, observation(in, 5, 1))
	got := evidenceLead(t, in).Route
	if got.Provider != route.ProviderDatabricks || got.Model != "claude-sonnet-5-5" {
		t.Fatalf("evidence admitted a model outside the pool/tier: %+v", got)
	}
}

func TestEvidenceRecoveringSurfaceIsScoped(t *testing.T) {
	in := evidenceInput(t)
	in.Quota, _ = quota.NewTracker("")
	e := in.Inventory.Entries[0]
	if err := in.Quota.RecordSurfaceHold(e.Provider.Login(e.Profile), e.Auth, route.SurfaceServing,
		"databricks-"+e.Model, quota.Hold{Until: in.Now.Add(-time.Second), Seen: in.Now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if got := evidenceLead(t, in).Route; got.Model == e.Model {
		t.Fatalf("recovering cell was preferred: %+v", got)
	}
	in.Now = in.Now.Add(time.Minute)
	if got := evidenceLead(t, in).Route; got.Model != e.Model {
		t.Fatalf("pressure preference failed to expire: %+v", got)
	}
}
