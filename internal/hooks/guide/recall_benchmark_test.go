package guide_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/guide"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

func openBenchGuideHandler(b *testing.B) (event.HookHandler, string) {
	b.Helper()
	tmp := b.TempDir()
	rulesDir := filepath.Join(tmp, "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		b.Fatal(err)
	}
	for i := range 15 {
		body := fmt.Sprintf("---\npaths:\n  - \"internal/pkg%d/**\"\n  - \"internal/bank/**\"\n---\n", i)
		for s := range 6 {
			body += fmt.Sprintf("## Rule %d Sec %d\nGuidance for memory recall cache routing %d.%d.\n\n", i, s, i, s)
		}
		if err := os.WriteFile(filepath.Join(rulesDir, fmt.Sprintf("r-%02d.md", i)), []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()
	m := instruction.DefaultManifest()
	dbPath := filepath.Join(tmp, "instruction", "guidance.db")
	idx, err := instruction.Open(ctx, tmp, dbPath, m)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := idx.Build(ctx); err != nil {
		_ = idx.Close()
		b.Fatal(err)
	}
	_ = idx.Close()
	return guide.New(guide.Options{StateDir: tmp, ConfigDir: tmp, DBPath: dbPath, Manifest: &m, MaxBytes: 3000}), tmp
}

func BenchmarkGuideHandlePreToolPath(b *testing.B) {
	h, root := openBenchGuideHandler(b)
	in := event.HookInput{
		Event:     event.PreToolUse,
		SessionID: "bench-seen",
		CWD:       root,
		ToolName:  "Read",
		ToolInput: map[string]any{"file_path": filepath.Join(root, "internal/bank/graph.go")},
	}
	// Prime once so the steady-state hot path (already seen) is measured without disk write skew.
	if _, err := h.Handle(b.Context(), in); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := h.Handle(b.Context(), in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGuideHandlePromptAck(b *testing.B) {
	h, root := openBenchGuideHandler(b)
	in := event.HookInput{Event: event.UserPromptSubmit, SessionID: "bench-ack", CWD: root, Prompt: "ok thanks looks good"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := h.Handle(b.Context(), in); err != nil {
			b.Fatal(err)
		}
	}
}
