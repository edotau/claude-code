package copilot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	sdk "github.com/github/copilot-sdk/go"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestDriverMetadataSessionConfigAndFleet(t *testing.T) {
	d := NewDriver("/bin/copilot")
	if d.Agent() != route.AgentCopilot || !slices.Equal(d.Runners(), []route.Runner{route.RunnerSDK}) {
		t.Fatalf("metadata = (%q, %v), want copilot/[sdk]", d.Agent(), d.Runners())
	}
	if _, err := NewDriver("").newClient(subagents.LaunchSpec{}); err == nil {
		t.Fatal("newClient with empty cliPath succeeded, want error")
	}
	spec := subagents.LaunchSpec{
		Workdir: "/tmp/work", SystemPrompt: "be concise", Tools: false,
		Route: route.Resolved{Model: "fixture-model", Effort: route.EffortMedium},
	}
	cfg := sessionConfig(spec)
	if cfg.Model != "fixture-model" || cfg.ReasoningEffort != "medium" || cfg.AvailableTools == nil || len(cfg.AvailableTools) != 0 {
		t.Fatalf("sessionConfig(tools=false) = %+v, want model/effort and empty allow-list", cfg)
	}
	if cfg.SystemMessage == nil || cfg.SystemMessage.Mode != "append" || cfg.SystemMessage.Content != "be concise" {
		t.Fatalf("SystemMessage = %+v, want append mode", cfg.SystemMessage)
	}
	bound := []subagents.AbilityPlan{{
		Ability: subagents.AbilityFanOut, Applied: true,
		Switch: &subagents.Switch{Kind: subagents.SwitchRPC, Name: fleetMethod, Value: "start"},
	}}
	if !fleetBound(bound) || fleetBound(nil) {
		t.Fatal("fleetBound did not distinguish applied fleet RPC switch")
	}
}

func TestEventStreamUsageAndErrors(t *testing.T) {
	h := newHandle(nil, subagents.LaunchSpec{})
	inTok, cacheTok, outTok := int64(120), int64(50), int64(30)
	h.onEvent(sdk.SessionEvent{Data: &sdk.AssistantMessageDeltaData{MessageID: "m1", DeltaContent: "hi "}})
	h.onEvent(sdk.SessionEvent{Data: &sdk.AssistantMessageDeltaData{MessageID: "m1", DeltaContent: "there"}})
	h.onEvent(sdk.SessionEvent{Data: &sdk.AssistantMessageData{MessageID: "m1", Content: "hi there"}})
	h.onEvent(sdk.SessionEvent{Data: &sdk.AssistantUsageData{InputTokens: &inTok, CacheReadTokens: &cacheTok, OutputTokens: &outTok}})
	h.onEvent(sdk.SessionEvent{Data: &sdk.SessionIdleData{}})

	comp, err := h.Wait(context.Background())
	if err != nil || comp.Status != status.DispatchOK || comp.Answer != "hi there" {
		t.Fatalf("Wait = (%+v, %v), want DispatchOK with answer", comp, err)
	}
	if comp.Usage.InputTokens != 70 || comp.Usage.CacheReadTokens != 50 || comp.Usage.OutputTokens != 30 {
		t.Fatalf("Usage = %+v, want net input=70 cache_read=50 output=30", comp.Usage)
	}
	textMsgs := 0
	for m := range h.Events() {
		if m.Kind == subagents.StreamText {
			textMsgs++
		}
	}
	if textMsgs != 2 {
		t.Fatalf("emitted %d StreamText events, want 2 (final message must not duplicate deltas)", textMsgs)
	}

	errHandle := newHandle(nil, subagents.LaunchSpec{})
	errHandle.onEvent(sdk.SessionEvent{Data: &sdk.SessionLimitsExhaustedRequestedData{MaxAiCredits: 10, UsedAiCredits: 10}})
	failed, err := errHandle.Wait(context.Background())
	if err != nil || failed.Status != status.DispatchFailed || failed.ErrorKind != status.ErrQuota || failed.Limit == nil || failed.Limit.Budget != meter.BudgetCost {
		t.Fatalf("limitsExhausted Wait = (%+v, %v), want ErrQuota with cost LimitHit", failed, err)
	}
}

func TestCachedRuntimeVersionSelection(t *testing.T) {
	tmp := t.TempDir()
	// Isolate cacheRoots from host user directories so only test fixtures are scanned.
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "xdg"))
	cacheRoot := filepath.Join(tmp, "cache")
	wantLine := fmt.Sprintf("export const SDK_PROTOCOL_VERSION = %d;\n", sdk.SDKProtocolVersion)
	writeVer := func(ver, body string) {
		p := filepath.Join(cacheRoot, "pkg", "darwin-arm64", ver, "copilot-sdk", "sdkProtocolVersion.d.ts")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeVer("1.2.0", wantLine)
	writeVer("1.10.0", wantLine)
	writeVer("9.0.0", "export const SDK_PROTOCOL_VERSION = 999999;\n")
	if got := cachedRuntime([]string{"COPILOT_CACHE_HOME=" + cacheRoot}); got != "1.10.0" {
		t.Fatalf("cachedRuntime = %q, want 1.10.0 (newest matching protocol)", got)
	}
	if !newer("1.10.0", "1.2.0") || newer("1.2.0", "1.2.0") {
		t.Fatal("newer failed numeric dotted version comparison")
	}
}
