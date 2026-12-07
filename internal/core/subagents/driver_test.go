package subagents_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestJSONRedactsLaunchEnvAndStreamRaw(t *testing.T) {
	spec := subagents.LaunchSpec{
		Workdir: "/tmp/work",
		Prompt:  "check",
		Env:     []string{"API_KEY=super-secret-value"},
	}
	specRaw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("Marshal LaunchSpec failed: %v", err)
	}
	if strings.Contains(string(specRaw), "super-secret-value") {
		t.Fatalf("LaunchSpec JSON leaked Env: %s", specRaw)
	}

	msg := subagents.StreamMsg{Kind: subagents.StreamText, Text: "ok", Raw: []byte("raw-agent-secret")}
	msgRaw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal StreamMsg failed: %v", err)
	}
	if strings.Contains(string(msgRaw), "raw-agent-secret") {
		t.Fatalf("StreamMsg JSON leaked Raw: %s", msgRaw)
	}
}
