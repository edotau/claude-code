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

func openBenchGuideDir(b *testing.B, writeManifest bool) (string, string, instruction.Manifest) {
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
	m := instruction.DefaultManifest()
	if writeManifest {
		manifestPath := filepath.Join(rulesDir, "manifest.json")
		if err := os.WriteFile(manifestPath, []byte(`{"schema":2,"enabled":true}`), 0o600); err != nil {
			b.Fatal(err)
		}
		loaded, err := instruction.LoadManifest(manifestPath)
		if err != nil {
			b.Fatal(err)
		}
		m = loaded
	}
	ctx := context.Background()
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
	return tmp, dbPath, m
}

func openBenchGuideHandler(b *testing.B) (event.HookHandler, string) {
	b.Helper()
	tmp, dbPath, m := openBenchGuideDir(b, false)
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

// openRepoGuideHandler indexes this repository's own rules and skills, so timings follow the real corpus size.
func openRepoGuideHandler(b *testing.B) (event.HookHandler, string) {
	b.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		b.Fatal(err)
	}
	m, err := instruction.LoadManifest(filepath.Join(root, "rules", "manifest.json"))
	if err != nil {
		m = instruction.DefaultManifest()
	}
	tmp := b.TempDir()
	dbPath := filepath.Join(tmp, "guidance.db")
	idx, err := instruction.Open(b.Context(), root, dbPath, m)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := idx.Build(b.Context()); err != nil {
		_ = idx.Close()
		b.Fatal(err)
	}
	_ = idx.Close()
	return guide.New(guide.Options{StateDir: tmp, ConfigDir: root, DBPath: dbPath, Manifest: &m}), root
}

// A fresh session each pass measures the unseen path: select, render and record what was offered.
func BenchmarkGuideRepoPreToolUnseen(b *testing.B) {
	h, root := openRepoGuideHandler(b)
	in := event.HookInput{Event: event.PreToolUse, CWD: root, ToolName: "Read",
		ToolInput: map[string]any{"file_path": filepath.Join(root, "internal/hooks/engine/dispatch.go")}}
	b.ReportAllocs()
	n := 0
	for b.Loop() {
		n++
		in.SessionID = fmt.Sprintf("bench-unseen-%d", n)
		if _, err := h.Handle(b.Context(), in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkGuideRepoPromptUnseen(b *testing.B) {
	h, root := openRepoGuideHandler(b)
	in := event.HookInput{Event: event.UserPromptSubmit, CWD: root,
		Prompt: "run benchmarks on the memory recall and hook dispatch paths and implement improvements"}
	b.ReportAllocs()
	n := 0
	for b.Loop() {
		n++
		in.SessionID = fmt.Sprintf("bench-prompt-%d", n)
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

func BenchmarkGuideHandlePreToolDiskManifest(b *testing.B) {
	tmp, dbPath, _ := openBenchGuideDir(b, true)
	h := guide.New(guide.Options{StateDir: tmp, ConfigDir: tmp, DBPath: dbPath, MaxBytes: 3000})
	in := event.HookInput{
		Event:     event.PreToolUse,
		SessionID: "bench-disk-manifest",
		CWD:       tmp,
		ToolName:  "Read",
		ToolInput: map[string]any{"file_path": filepath.Join(tmp, "internal/bank/graph.go")},
	}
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
