package route

import (
	"testing"
	"time"
)

func TestPoolTopologyAndCatalog(t *testing.T) {
	cat := PoolCatalog{
		Default: "opencode-pi",
		Profiles: map[string]PoolTopology{
			"opencode-pi": {
				Middle: TierPoolSpec{
					AgentType:      "opencode",
					Route:          Overlay{Provider: ProviderDatabricks, Runner: RunnerServe, Tier: TierFast, Env: map[string]string{"A": "1"}},
					WarmWorkers:    2,
					MaxWorkers:     4,
					IdleTTLSeconds: 900,
					Capabilities:   []string{"code_mode", "fan_out"},
				},
				Leaf: TierPoolSpec{
					AgentType:      "claude",
					Route:          Overlay{Runner: RunnerPi, Pool: PoolDatabricks, Tier: TierFast},
					WarmWorkers:    2,
					MaxWorkers:     12,
					IdleTTLSeconds: 600,
					SpreadProfiles: true,
				},
			},
		},
	}
	if !cat.Valid() {
		t.Fatal("Valid() = false, want true")
	}
	active, ok := cat.Active()
	if !ok || active.Name != "opencode-pi" {
		t.Fatalf("Active() = (%+v, %v), want opencode-pi", active, ok)
	}
	if active.EffectiveMaxDepth() != 6 || active.EffectiveMaxLevels() != 2 || active.Cooldown() != 2*time.Second {
		t.Fatalf("defaults = (depth=%d, cooldown=%s), want (6, 2s)", active.EffectiveMaxDepth(), active.Cooldown())
	}
	if active.Middle.IdleTTL() != 900*time.Second || active.Leaf.EffectiveMaxWorkers(4) != 12 {
		t.Fatalf("tier bounds = (%s, %d)", active.Middle.IdleTTL(), active.Leaf.EffectiveMaxWorkers(4))
	}

	ov := active.Middle.EffectiveOverlay(Overlay{Model: "claude-haiku-5-5", Env: map[string]string{"B": "2"}})
	if ov.Agent != AgentOpencode || ov.Runner != RunnerServe || ov.Model != "claude-haiku-5-5" || ov.Env["A"] != "1" || ov.Env["B"] != "2" {
		t.Fatalf("EffectiveOverlay = %+v", ov)
	}

	// Mutating returned topology must not alias catalog state.
	active.Middle.Capabilities[0] = "mutated"
	again, _ := cat.Active()
	if again.Middle.Capabilities[0] != "code_mode" {
		t.Fatalf("Active() aliased Capabilities: %+v", again.Middle.Capabilities)
	}
}

func TestPoolTopologyValidation(t *testing.T) {
	valid := map[string]PoolTopology{"a": {Middle: TierPoolSpec{AgentType: "opencode"}, Leaf: TierPoolSpec{AgentType: "claude"}}}
	bad := PoolCatalog{Default: "missing", Profiles: valid}
	if bad.Valid() {
		t.Fatal("missing default should fail Valid()")
	}
	badBounds := PoolTopology{
		Middle: TierPoolSpec{AgentType: "opencode", WarmWorkers: 5, MaxWorkers: 2},
		Leaf:   TierPoolSpec{AgentType: "claude"},
	}
	if badBounds.Valid() {
		t.Fatal("MaxWorkers < WarmWorkers should fail Valid()")
	}
	if !PoolRoleMiddle.Valid() || !PoolRoleLeaf.Valid() || PoolRole("bogus").Valid() {
		t.Fatal("PoolRole.Valid failed")
	}
}

func TestOverlayMergeAndIsZero(t *testing.T) {
	if !(Overlay{}).IsZero() || (Overlay{Direct: true}).IsZero() || (Overlay{Env: map[string]string{"A": "1"}}).IsZero() {
		t.Fatal("IsZero mismatch")
	}
	base := Overlay{
		Agent: AgentClaude, Provider: ProviderDatabricks, Profile: "dev",
		Account: "acct-a", Auth: AuthModeOAuth, Model: "sonnet", Env: map[string]string{"A": "1"},
	}
	kept := base.Merge(Overlay{Model: "opus", Env: map[string]string{"B": "2"}})
	if kept.Account != "acct-a" || kept.Auth != AuthModeOAuth || kept.Profile != "dev" || kept.Model != "opus" || kept.Env["A"] != "1" || kept.Env["B"] != "2" {
		t.Fatalf("Merge preserving identity = %+v", kept)
	}
	switched := base.Merge(Overlay{Provider: ProviderAnthropic, Account: "personal"})
	if switched.Provider != ProviderAnthropic || switched.Profile != "" || switched.Account != "personal" || switched.Auth != "" {
		t.Fatalf("Merge switching provider leaked stale identity: %+v", switched)
	}
	// Mutating merged env must not alias base.Env.
	kept.Env["A"] = "mutated"
	if base.Env["A"] != "1" {
		t.Fatalf("Merge aliased base.Env: %+v", base.Env)
	}
}
