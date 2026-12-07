package workflow_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/flow/workflow"
)

func TestDecodeHandback(t *testing.T) {
	got, err := workflow.DecodeHandback("Summary.\n```json\n{\"status\":\"DONE\",\"meta\":{\"k\":\"a\\\"b\"}}\n```")
	if err != nil || got["status"] != "DONE" {
		t.Fatalf("DecodeHandback = %v, %v", got, err)
	}
	for _, bad := range []string{"plain text", `{"ok":true} trailing`, `{"unterminated":`} {
		if _, err := workflow.DecodeHandback(bad); err == nil {
			t.Fatalf("DecodeHandback accepted %q", bad)
		}
	}
}
