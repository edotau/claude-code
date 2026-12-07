package route_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestOverlayAndRunnerValidation(t *testing.T) {
	if route.RunnerAuto.Valid() || !route.RunnerPi.Valid() {
		t.Fatal("RunnerAuto must not be a valid concrete Runner")
	}

	if !(route.Overlay{}).Valid() {
		t.Fatal("empty Overlay should be valid")
	}
	valid := route.Overlay{
		Agent:    route.AgentCodex,
		Provider: route.ProviderOpenAI,
		Profile:  "work",
		Model:    "gpt-5",
		Runner:   route.RunnerAuto,
		Tier:     route.TierDeep,
		Effort:   route.EffortHigh,
		Pool:     route.PoolAuto,
		Fallback: route.FallbackPin,
	}
	if !valid.Valid() {
		t.Fatal("valid Overlay with RunnerAuto rejected")
	}
	bad := valid
	bad.Model = "openai/gpt-5"
	if bad.Valid() {
		t.Fatal("Overlay with provider-prefixed Model should be invalid")
	}
}
