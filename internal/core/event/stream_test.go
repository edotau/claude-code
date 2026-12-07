package event_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestEnumsAndStreamEnvelopeJSON(t *testing.T) {
	if !event.SessionStart.IsValid() || event.HookEvent("Unknown").IsValid() {
		t.Fatal("HookEvent.IsValid mismatch")
	}
	if !event.ActionRewrite.IsValid() || event.HookAction("deny").IsValid() {
		t.Fatal("HookAction.IsValid must accept non-blocking actions and reject deny")
	}

	env := event.StreamEnvelope{
		Schema: event.StreamSchema,
		Kind:   subagents.StreamText, Text: "hi", Raw: []byte("secret-raw"),
	}
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("Marshal StreamEnvelope failed: %v", err)
	}
	if strings.Contains(string(raw), "secret-raw") {
		t.Fatalf("StreamEnvelope JSON leaked Raw bytes: %s", raw)
	}
	var back event.StreamEnvelope
	if err := json.Unmarshal(raw, &back); err != nil || back.Schema != event.StreamSchema || back.Text != "hi" {
		t.Fatalf("round-trip StreamEnvelope = (%+v, %v)", back, err)
	}
}
