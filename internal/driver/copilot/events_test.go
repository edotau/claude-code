package copilot

import (
	"context"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	sdk "github.com/github/copilot-sdk/go"
)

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
