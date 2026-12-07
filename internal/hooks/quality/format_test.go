package quality_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/quality"
)

func TestPostToolUseFormatsGoImmediately(t *testing.T) {
	repo := t.TempDir()
	goFile := filepath.Join(repo, "sample.go")
	if err := os.WriteFile(goFile, []byte("package p\nfunc   Hi( )string{return \"ok\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := quality.New(quality.Options{StateDir: t.TempDir(), RepoRoot: repo})
	dec, err := h.Handle(context.Background(), event.HookInput{
		Event:     event.PostToolUse,
		SessionID: "sess-fmt-1",
		ToolName:  "Edit",
		ToolInput: map[string]any{"file_path": goFile},
	})
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if !strings.Contains(dec.AdditionalContext, "formatted ") || !strings.Contains(dec.AdditionalContext, "sample.go") {
		t.Fatalf("AdditionalContext = %q, want formatted note for sample.go", dec.AdditionalContext)
	}
	if strings.Contains(dec.AdditionalContext, "needs formatting") {
		t.Fatalf("lint still reported needs formatting after immediate format: %q", dec.AdditionalContext)
	}
	got, err := os.ReadFile(goFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "func Hi() string { return \"ok\" }") {
		t.Fatalf("sample.go = %q", string(got))
	}
}
