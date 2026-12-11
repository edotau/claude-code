package instruction_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/tools/instruction"
)

func openBenchInstructionIndex(b *testing.B) (*instruction.Index, string) {
	b.Helper()
	ctx := context.Background()
	root := b.TempDir()
	for _, sub := range []string{"rules", "skills/wf", "internal/bank", "internal/tools/codegraph"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			b.Fatal(err)
		}
	}
	for i := range 20 {
		var body string
		if i < 10 {
			body = fmt.Sprintf("---\npaths:\n  - \"internal/pkg%d/**\"\n  - \"internal/bank/**\"\n---\n", i)
		}
		for s := range 8 {
			body += fmt.Sprintf("## Rule %d Section %d\nGuidance for memory recall cache routing graph layer %d.%d.\n\n", i, s, i, s)
		}
		if err := os.WriteFile(filepath.Join(root, "rules", fmt.Sprintf("rule-%02d.md", i)), []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("## Overview\nCore harness guidance.\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	m := instruction.DefaultManifest()
	m.Triggers = []instruction.Trigger{
		{Commands: []string{"claude-code memory", "go test"}, Sections: []instruction.SectionID{"rules/rule-00.md#Rule 0 Section 0", "rules/rule-00.md#Rule 0 Section 1"}},
	}
	dbPath := filepath.Join(b.TempDir(), "guidance.db")
	rw, err := instruction.Open(ctx, root, dbPath, m)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := rw.Build(ctx); err != nil {
		_ = rw.Close()
		b.Fatal(err)
	}
	_ = rw.Close()
	ro, err := instruction.OpenReadOnly(ctx, dbPath, m)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ro.Close() })
	return ro, root
}

func BenchmarkSelectPromptAck(b *testing.B) {
	ro, root := openBenchInstructionIndex(b)
	req := instruction.Request{For: instruction.ForPrompt, Text: "ok thanks looks good", Workdir: root}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ro.Select(b.Context(), req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSelectPromptLexical(b *testing.B) {
	ro, root := openBenchInstructionIndex(b)
	req := instruction.Request{For: instruction.ForPrompt, Text: "memory recall cache routing graph layer", Workdir: root}
	b.ReportAllocs()
	for b.Loop() {
		res, err := ro.Select(b.Context(), req)
		if err != nil || len(res.Hits) == 0 {
			b.Fatalf("Select: hits=%d err=%v", len(res.Hits), err)
		}
	}
}

func BenchmarkSelectPreToolPath(b *testing.B) {
	ro, root := openBenchInstructionIndex(b)
	req := instruction.Request{For: instruction.ForPath, Paths: []string{"internal/bank/graph.go"}, Workdir: root}
	b.ReportAllocs()
	for b.Loop() {
		res, err := ro.Select(b.Context(), req)
		if err != nil || len(res.Hits) == 0 {
			b.Fatalf("Select path: hits=%d err=%v", len(res.Hits), err)
		}
	}
}

func BenchmarkSelectPreToolTrigger(b *testing.B) {
	ro, root := openBenchInstructionIndex(b)
	req := instruction.Request{For: instruction.ForCommand, Command: "claude-code memory recall codegraph", Workdir: root}
	b.ReportAllocs()
	for b.Loop() {
		res, err := ro.Select(b.Context(), req)
		if err != nil || len(res.Hits) == 0 {
			b.Fatalf("Select trigger: hits=%d err=%v", len(res.Hits), err)
		}
	}
}
