package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestContextSearchDeltaReachesCLI(t *testing.T) {
	for _, raw := range []string{`{"query":"needle","delta":true}`, `{"query":"needle","delta":false}`} {
		var in toolInput
		if err := json.Unmarshal([]byte(raw), &in); err != nil {
			t.Fatal(err)
		}
		run, errText := planTool("harness", IPCToolArgs{Name: "ctx_search", SessionID: "leaf"}, in)
		if errText != "" || slices.Contains(run.argv, "--delta") != in.Delta {
			t.Fatalf("delta=%t argv=%v error=%s", in.Delta, run.argv, errText)
		}
	}
}

func TestContextDeltaRequiresIdentifiedPiTurn(t *testing.T) {
	run, errText := planTool("harness", IPCToolArgs{Name: "ctx_search"}, toolInput{Query: "needle", Delta: true})
	if errText != "" || slices.Contains(run.argv, "--delta") {
		t.Fatalf("unidentified turn used delta: %v %s", run.argv, errText)
	}
}

func TestPiToolSessionStaysInChildEnvironment(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("shell fixture requires Unix")
	}
	t.Setenv("CLAUDE_CODE_DISPATCH_ID", "parent")
	bin := filepath.Join(t.TempDir(), "harness")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s' \"$CLAUDE_CODE_DISPATCH_ID\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"leaf-one", "leaf-two"} {
		out, err := execTool(bin)(t.Context(), IPCToolArgs{Name: "ctx_search", SessionID: sid,
			Input: json.RawMessage(`{"query":"needle","delta":true}`)})
		if err != nil || out.IsError || out.Text != sid || os.Getenv("CLAUDE_CODE_DISPATCH_ID") != "parent" {
			t.Fatalf("session=%s output=%+v error=%v", sid, out, err)
		}
	}
}
