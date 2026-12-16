package routing_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

const (
	alpha  = route.RouteID("claude@databricks·alpha/fixture-sonnet")
	beta   = route.RouteID("claude@databricks·beta/fixture-sonnet")
	direct = route.RouteID("claude@anthropic·main/fixture-sonnet")
	codex  = route.RouteID("codex@openai·main/fixture-gpt")
)

var planTime = time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)

// closedInventory lists the four reachable cells in inventory order; the claude pin names the first.
func closedInventory() reach.Inventory {
	cell := func(id route.RouteID, wire route.Wire) reach.ReachEntry {
		return reach.ReachEntry{Agent: id.Agent(), Provider: id.Login().Provider(), Profile: id.Login().Profile(),
			Model: id.Model(), Wire: wire, Runner: route.RunnerCLI, Exposure: reach.ExposureProxy, Verified: true}
	}
	return reach.Inventory{Schema: 1, Entries: []reach.ReachEntry{
		cell(alpha, route.WireAnthropic), cell(beta, route.WireAnthropic),
		cell(direct, route.WireAnthropic), cell(codex, route.WireResponses),
	}}
}

// planCase: hops are "<role> <route>" in dispatch order, skips sorted "<gate> <route>", reason a RoutePlan.Reason part.
type planCase struct {
	name    string
	overlay route.Overlay
	edit    func(*pick.Input)
	hops    []string
	skips   []string
	reason  string
	wantErr error
}

func planCases(t *testing.T) []planCase {
	held, err := quota.NewTracker("")
	if err != nil {
		t.Fatal(err)
	}
	if err := held.RecordQuotaExhausted(alpha.Login(), alpha.Model(), planTime.Add(time.Hour), planTime); err != nil {
		t.Fatal(err)
	}
	claude := route.Overlay{Agent: route.AgentClaude}
	return []planCase{
		{name: "agent pin leads and --fallback none stops after it",
			overlay: route.Overlay{Agent: route.AgentClaude, Fallback: route.FallbackNone},
			hops:    []string{"lead " + string(alpha)},
			skips:   []string{"mode " + string(beta), "mode " + string(direct), "mode " + string(codex)}},
		{name: "explicit profile and model lead over the pin",
			overlay: route.Overlay{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "beta", Model: "fixture-sonnet"},
			hops:    []string{"lead " + string(beta)},
			skips:   []string{"mode " + string(alpha), "mode " + string(direct), "model " + string(codex)}},
		{name: "agents fallback adds same-model siblings after the lead",
			overlay: route.Overlay{Agent: route.AgentClaude, Fallback: route.FallbackAgents},
			hops:    []string{"lead " + string(alpha), "sibling " + string(beta), "sibling " + string(direct)},
			skips:   []string{"mode " + string(codex)}},
		{name: "unserved model fails with nearest ids, never a swap",
			overlay: route.Overlay{Agent: route.AgentClaude, Model: "fixture-sonet"},
			skips:   []string{"unserved "}, reason: "nearest served IDs: fixture-sonnet", wantErr: models.ErrUnserved},
		{name: "login that needs login is skipped by the login gate", overlay: claude,
			edit: func(in *pick.Input) {
				in.Inventory.Logins = map[route.LoginID]reach.LoginState{
					alpha.Login(): {Login: alpha.Login(), Health: reach.HealthNeedsLogin}}
			},
			skips:  []string{"login " + string(alpha), "mode " + string(beta), "mode " + string(direct), "mode " + string(codex)},
			reason: "no route is eligible (4 rejected candidates); login: "},
		{name: "model listed but not ready is skipped as unserved", overlay: claude,
			edit: func(in *pick.Input) {
				in.Inventory.Served = map[route.LoginID][]reach.ServedModel{
					alpha.Login(): {{ID: alpha.Model(), Wire: route.WireAnthropic, State: "pending"}}}
			},
			skips:  []string{"unserved " + string(alpha), "mode " + string(beta), "mode " + string(direct), "mode " + string(codex)},
			reason: "listed but not ready (pending)"},
		{name: "observed quota cooldown is skipped by the quota gate", overlay: claude,
			edit:   func(in *pick.Input) { in.Quota = held },
			skips:  []string{"quota " + string(alpha), "mode " + string(beta), "mode " + string(direct), "mode " + string(codex)},
			reason: "quota: observed cooldown until "},
		{name: "empty inventory names the missing pinned cell", overlay: claude,
			edit:  func(in *pick.Input) { in.Inventory.Entries = nil },
			skips: []string{"row "}, reason: "has no cell in the closed inventory"},
	}
}

func TestPlanIsExplainable(t *testing.T) {
	pins, err := table.LoadJSON([]byte(
		`{"schema":1,"pool":"auto","pins":{"claude":{"provider":"databricks","profile":"alpha","model":"fixture-sonnet"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range planCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			in := pick.Input{Overlay: tc.overlay, Inventory: closedInventory(), Table: pins, Now: planTime}
			if tc.edit != nil {
				tc.edit(&in)
			}
			plan, err := pick.Plan(in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Plan error = %v, want %v", err, tc.wantErr)
			}
			checkPlan(t, plan, tc)
		})
	}
}

// checkPlan compares hops and skips, then the invariants every plan keeps: a lead first, and a reason for nothing.
func checkPlan(t *testing.T, plan route.RoutePlan, tc planCase) {
	t.Helper()
	hops, skips := hopLines(t, plan, tc.overlay.Model), skipLines(t, plan)
	want := slices.Sorted(slices.Values(tc.skips))
	if !slices.Equal(hops, tc.hops) || !slices.Equal(skips, want) {
		t.Fatalf("hops = %q, skips = %q\nwant hops %q, skips %q", hops, skips, tc.hops, want)
	}
	if len(plan.Hops) == 0 && plan.Reason == "" {
		t.Fatal("empty plan carries no reason")
	}
	if !strings.Contains(plan.Reason, tc.reason) {
		t.Fatalf("reason = %q, want it to contain %q", plan.Reason, tc.reason)
	}
}

// hopLines renders "<role> <route>" per hop; an explicitly requested model must be the one every hop runs.
func hopLines(t *testing.T, plan route.RoutePlan, asked route.ModelID) []string {
	t.Helper()
	var lines []string
	for i, hop := range plan.Hops {
		lines = append(lines, fmt.Sprintf("%s %s", hop.Role, hop.Route.ID()))
		if hop.N != i+1 || hop.Reason == "" || !hop.Route.Valid() {
			t.Errorf("hop %d = %+v, want position %d, a reason and a valid route", i, hop, i+1)
		}
		if asked != "" && hop.Route.Model != asked {
			t.Errorf("hop %d runs %q, but %q was requested", i, hop.Route.Model, asked)
		}
	}
	return lines
}

// skipLines renders "<gate> <route>" per rejected candidate, sorted; none may lack its gate or reason.
func skipLines(t *testing.T, plan route.RoutePlan) []string {
	t.Helper()
	var lines []string
	for _, skip := range plan.Skipped {
		lines = append(lines, skip.Gate+" "+string(skip.Route))
		if skip.Gate == "" || skip.Reason == "" {
			t.Errorf("skip %+v has no gate or reason", skip)
		}
	}
	slices.Sort(lines)
	return lines
}

func TestPlanRejectsBadRequests(t *testing.T) {
	tests := []struct {
		name    string
		overlay route.Overlay
		now     time.Time
		wantErr string
	}{
		{"route prefix in the model", route.Overlay{Agent: route.AgentClaude, Model: "databricks/fixture-sonnet"}, planTime, "plain model ID"},
		{"runner named as an agent", route.Overlay{Agent: "pi"}, planTime, "invalid agent"},
		{"no snapshot time", route.Overlay{Agent: route.AgentClaude}, time.Time{}, "snapshot time"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := pick.Plan(pick.Input{Overlay: tc.overlay, Inventory: closedInventory(), Now: tc.now})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Plan error = %v, want one containing %q", err, tc.wantErr)
			}
			if len(plan.Hops) != 0 || plan.Reason != err.Error() {
				t.Fatalf("plan = %d hops, reason %q; want no hop and the error as the reason", len(plan.Hops), plan.Reason)
			}
		})
	}
}
