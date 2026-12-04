package registry

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// stubDriver carries only identity and ability rows; Bind and MapCodeMode never start a session.
type stubDriver struct {
	agent   route.AgentID
	runners []route.Runner
	rows    []subagents.AbilityRow
}

func (d stubDriver) Agent() route.AgentID                    { return d.agent }
func (d stubDriver) Runners() []route.Runner                 { return d.runners }
func (d stubDriver) Abilities() []subagents.AbilityRow       { return d.rows }
func (d stubDriver) Version(context.Context) (string, error) { return "stub", nil }
func (d stubDriver) Start(context.Context, subagents.LaunchSpec) (subagents.SessionHandle, error) {
	panic("registry tests never start a session")
}

var (
	claudeCodeMode = subagents.Switch{Kind: subagents.SwitchSettingsEnv, Name: "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", Value: "on"}
	copilotFanOut  = subagents.Switch{Kind: subagents.SwitchRPC, Name: "fleet", Value: "start"}
)

// testRegistry mirrors the shipped catalog's shape: claude code_mode is verified but direct-only on cli,
// opencode code_mode is unverified, and copilot fan_out is verified on its sdk runner.
func testRegistry(t *testing.T) *Registry {
	t.Helper()
	g, err := New(
		stubDriver{agent: route.AgentClaude, runners: []route.Runner{route.RunnerCLI}, rows: []subagents.AbilityRow{
			{Ability: subagents.AbilityCodeMode, Switch: claudeCodeMode, DirectOnly: true, Runners: []route.Runner{route.RunnerCLI}, Verified: true},
		}},
		stubDriver{agent: route.AgentOpencode, runners: []route.Runner{route.RunnerServe, route.RunnerCLI}, rows: []subagents.AbilityRow{
			{Ability: subagents.AbilityCodeMode, Switch: subagents.Switch{Kind: subagents.SwitchEnv, Name: "OPENCODE_EXPERIMENTAL_CODE_MODE", Value: "on"},
				Runners: []route.Runner{route.RunnerServe, route.RunnerCLI}},
		}},
		stubDriver{agent: route.AgentCopilot, runners: []route.Runner{route.RunnerSDK}, rows: []subagents.AbilityRow{
			{Ability: subagents.AbilityFanOut, Switch: copilotFanOut, Runners: []route.Runner{route.RunnerSDK}, Verified: true},
		}},
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return g
}

func onRoute(agent route.AgentID, runner route.Runner, direct bool) route.Resolved {
	return route.Resolved{Agent: agent, Runner: runner, Direct: direct, ViaProxy: !direct}
}

func wantApplied(t *testing.T, p subagents.AbilityPlan, used subagents.Via) {
	t.Helper()
	if !p.Applied || p.Used != used || p.Reason != "" {
		t.Fatalf("plan = %+v, want applied via %q with no reason", p, used)
	}
}

func wantRefused(t *testing.T, p subagents.AbilityPlan, reason string) {
	t.Helper()
	if p.Applied || p.Used != "" || p.Switch != nil || !strings.Contains(p.Reason, reason) {
		t.Fatalf("plan = %+v, want unapplied with reason containing %q", p, reason)
	}
}

func TestBindHarnessAndPi(t *testing.T) {
	g := testRegistry(t)
	piRoute := onRoute(route.AgentCodex, route.RunnerPi, false)

	wantApplied(t, g.Bind(subagents.AbilityCodeMode, subagents.ViaHarness, piRoute), subagents.ViaHarness)
	wantApplied(t, g.Bind(subagents.AbilityCodeMode, "", piRoute), subagents.ViaHarness) // omitted means harness
	wantApplied(t, g.Bind(subagents.AbilityCodeOnly, subagents.ViaPi, piRoute), subagents.ViaHarness)
	wantApplied(t, g.Bind(subagents.AbilityFanOut, subagents.ViaHarness, onRoute(route.AgentCodex, route.RunnerCLI, true)), subagents.ViaHarness)

	cli := onRoute(route.AgentCodex, route.RunnerCLI, true)
	wantRefused(t, g.Bind(subagents.AbilityCodeMode, subagents.ViaHarness, cli), `needs runner pi, route runner is "cli"`)
	wantRefused(t, g.Bind(subagents.AbilityFanOut, subagents.ViaPi, piRoute), "pi provides code_mode/code_only only")
	wantRefused(t, g.Bind("telepathy", subagents.ViaHarness, piRoute), `unknown ability "telepathy"`)
	wantRefused(t, g.Bind(subagents.AbilityCodeMode, "nonesuch", piRoute), `unknown agent "nonesuch"`)
}

func TestBindNativeOnOwnRoute(t *testing.T) {
	g := testRegistry(t)

	p := g.Bind(subagents.AbilityCodeMode, subagents.ViaNative, onRoute(route.AgentClaude, route.RunnerCLI, true))
	wantApplied(t, p, subagents.ViaNative)
	if p.Agent != route.AgentClaude || p.Switch == nil || *p.Switch != claudeCodeMode {
		t.Fatalf("native plan = %+v, want claude with its code_mode switch", p)
	}

	cases := []struct {
		name   string
		r      route.Resolved
		reason string
	}{
		{"direct-only row on a proxied route", onRoute(route.AgentClaude, route.RunnerCLI, false), "direct-only and the route is not direct"},
		{"runner mismatch", onRoute(route.AgentClaude, route.RunnerHTTP, true), `does not support runner "http"`},
		{"unverified row is reported, not substituted", onRoute(route.AgentOpencode, route.RunnerServe, true), "opencode native code_mode is unverified"},
		{"agent without the row", onRoute(route.AgentCodex, route.RunnerCLI, true), "codex has no native code_mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := g.Bind(subagents.AbilityCodeMode, subagents.ViaNative, tc.r)
			wantRefused(t, p, tc.reason)
			if p.Agent != tc.r.Agent {
				t.Fatalf("plan agent = %q, want the route's agent %q", p.Agent, tc.r.Agent)
			}
		})
	}
}

func TestBindExplicitAgent(t *testing.T) {
	g := testRegistry(t)
	codexCLI := onRoute(route.AgentCodex, route.RunnerCLI, false)

	// A verified row on another agent runs on that agent's own route, so this route's runner and directness do not apply.
	p := g.Bind(subagents.AbilityCodeMode, subagents.Via(route.AgentClaude), codexCLI)
	wantApplied(t, p, subagents.ViaNative)
	if p.Agent != route.AgentClaude {
		t.Fatalf("plan agent = %q, want claude", p.Agent)
	}
	p = g.Bind(subagents.AbilityFanOut, subagents.Via(route.AgentCopilot), codexCLI)
	wantApplied(t, p, subagents.ViaNative)
	if p.Switch == nil || *p.Switch != copilotFanOut {
		t.Fatalf("copilot switch = %+v, want %+v", p.Switch, copilotFanOut)
	}

	// Unverified stays unverified even when named explicitly; the reason lists what would fit instead.
	p = g.Bind(subagents.AbilityCodeMode, subagents.Via(route.AgentOpencode), onRoute(route.AgentCodex, route.RunnerPi, false))
	wantRefused(t, p, "unverified")
	if !strings.Contains(p.Reason, "can run it here: harness") {
		t.Fatalf("reason %q should name the harness as a fit on a pi route", p.Reason)
	}
	wantRefused(t, g.Bind(subagents.AbilityFanOut, subagents.Via(route.AgentClaude), codexCLI), "claude has no native fan_out")
}

func TestMapCodeModeVendors(t *testing.T) {
	g := testRegistry(t)
	if got := CodeModeVendors(); !slices.Equal(got, []string{"claude", "pi", "opencode"}) {
		t.Fatalf("CodeModeVendors = %v", got)
	}
	piRoute := onRoute(route.AgentCodex, route.RunnerPi, false)

	c := g.MapCodeMode("claude", subagents.AbilityCodeMode, piRoute)
	if c.Vendor != "claude" || c.Agent != route.AgentClaude || c.Runner != route.RunnerCLI || !c.Plan.Applied {
		t.Fatalf("claude target = %+v", c)
	}
	p := g.MapCodeMode("PI", "", piRoute) // vendor is case-insensitive; an empty mode means code_mode
	if p.Vendor != "pi" || p.Runner != route.RunnerPi || p.Plan.Ability != subagents.AbilityCodeMode || p.Plan.Used != subagents.ViaHarness {
		t.Fatalf("pi target = %+v", p)
	}
	o := g.MapCodeMode("opencode", subagents.AbilityCodeMode, piRoute)
	if o.Vendor != "opencode" || o.Runner != route.RunnerServe || o.Plan.Applied || !strings.Contains(o.Plan.Reason, "unverified") {
		t.Fatalf("opencode target on a pi route = %+v, want serve runner and an unverified reason", o)
	}
	if o := g.MapCodeMode("opencode", subagents.AbilityCodeMode, onRoute(route.AgentOpencode, route.RunnerCLI, true)); o.Runner != route.RunnerCLI {
		t.Fatalf("opencode keeps its own cli runner, got %q", o.Runner)
	}
}

func TestMapCodeModeAuto(t *testing.T) {
	g := testRegistry(t)
	cases := []struct {
		name   string
		vendor string
		r      route.Resolved
		want   string
	}{
		{"pi runner prefers pi", "auto", onRoute(route.AgentClaude, route.RunnerPi, false), "pi"},
		{"direct claude prefers claude", "", onRoute(route.AgentClaude, route.RunnerCLI, true), "claude"},
		{"opencode falls through unverified opencode and non-pi harness to claude", " Auto ", onRoute(route.AgentOpencode, route.RunnerServe, true), "claude"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := g.MapCodeMode(tc.vendor, subagents.AbilityCodeMode, tc.r)
			if got.Vendor != tc.want || !got.Plan.Applied {
				t.Fatalf("auto picked %+v, want applied %q", got, tc.want)
			}
		})
	}

	// With nothing applicable, auto reports the first preference's refusal rather than inventing a binding.
	only, err := New(stubDriver{agent: route.AgentOpencode, runners: []route.Runner{route.RunnerServe}})
	if err != nil {
		t.Fatal(err)
	}
	got := only.MapCodeMode("auto", subagents.AbilityCodeMode, onRoute(route.AgentCodex, route.RunnerCLI, false))
	if got.Vendor != "pi" || got.Plan.Applied || !strings.Contains(got.Plan.Reason, "needs runner pi") {
		t.Fatalf("auto with no fit = %+v, want pi's refusal", got)
	}
}

func TestMapCodeModeAbilities(t *testing.T) {
	g := testRegistry(t)
	direct := onRoute(route.AgentClaude, route.RunnerCLI, true)

	if c := g.MapCodeMode("claude", subagents.AbilityCodeMode, direct); !c.Plan.Applied {
		t.Fatalf("claude code_mode = %+v, want applied", c)
	}
	c := g.MapCodeMode("claude", subagents.AbilityCodeOnly, direct)
	if c.Plan.Ability != subagents.AbilityCodeOnly || c.Plan.Applied || !strings.Contains(c.Plan.Reason, "has no native code_only") {
		t.Fatalf("claude code_only = %+v, want an honest refusal", c)
	}
	if p := g.MapCodeMode("pi", subagents.AbilityCodeOnly, onRoute(route.AgentClaude, route.RunnerPi, false)); !p.Plan.Applied {
		t.Fatalf("pi code_only = %+v, want applied", p)
	}

	u := g.MapCodeMode("gemini", subagents.AbilityCodeMode, direct)
	if u.Plan.Applied || !strings.Contains(u.Plan.Reason, "want claude, pi, or opencode") {
		t.Fatalf("unknown vendor = %+v", u)
	}
	f := g.MapCodeMode("claude", subagents.AbilityFanOut, direct)
	if f.Plan.Applied || !strings.Contains(f.Plan.Reason, "not a code-mode ability") {
		t.Fatalf("fan_out through MapCodeMode = %+v, want rejection", f)
	}
}
