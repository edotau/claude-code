package mask

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestHandleMasksSecretsAndTrimsHelpOutput(t *testing.T) {
	t.Setenv("CODEMODE", "off")
	t.Setenv("CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "off")
	t.Setenv("OPENCODE_FLAGS", "")
	const secret = "opaque-hook-fixture-445566"
	var b strings.Builder
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&b, "line %02d usage details token=%s\n", i, secret)
	}
	longOut := b.String()
	h := New(Options{StateDir: t.TempDir(), Timeout: 5 * time.Millisecond, Values: []string{secret}})

	helpDec, err := h.Handle(context.Background(), event.HookInput{
		Event:        event.PostToolUse,
		ToolName:     "Bash",
		ToolInput:    map[string]any{"command": "claude-code --help"},
		ToolResponse: map[string]any{"stdout": longOut, "stderr": "", "interrupted": false},
	})
	if err != nil || helpDec.Action != event.ActionNotify {
		t.Fatalf("help Handle = (%+v, %v), want ActionNotify", helpDec, err)
	}
	helpMap, ok := helpDec.MaskedOutput.(map[string]any)
	if !ok || helpMap["interrupted"] != false {
		t.Fatalf("help MaskedOutput lost Bash map shape: %#v", helpDec.MaskedOutput)
	}
	helpStdout, _ := helpMap["stdout"].(string)
	if strings.Contains(helpStdout, secret) || !strings.Contains(helpStdout, "[REDACTED]") {
		t.Fatalf("help stdout failed secret redaction: %q", helpStdout)
	}
	if !strings.Contains(helpStdout, "claude-code --help | rg <flag>") || strings.Contains(helpDec.SystemMessage, secret) {
		t.Fatalf("help output missing search hint or leaked secret: %q", helpStdout)
	}

	regularDec, err := h.Handle(context.Background(), event.HookInput{
		Event:        event.PostToolUse,
		ToolName:     "Bash",
		ToolInput:    map[string]any{"command": "claude-code doctor"},
		ToolResponse: map[string]any{"stdout": longOut, "stderr": "", "interrupted": false},
	})
	if err != nil {
		t.Fatalf("regular Handle error: %v", err)
	}
	regularStdout, _ := regularDec.MaskedOutput.(map[string]any)["stdout"].(string)
	if strings.Contains(regularStdout, "[trimmed ") || strings.Contains(regularStdout, secret) {
		t.Fatalf("non-help Bash output must stay untrimmed and redacted: %q", regularStdout)
	}
}
