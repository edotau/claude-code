package instruction_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/tools/instruction"
)

func TestBuildAndSelectRoundTrip(t *testing.T) {
	ctx, root, dbPath := context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "instruction.db")
	writeFile(t, filepath.Join(root, "CLAUDE.md"),
		"## Overview\nCore guidance.\n```md\n## Fenced Heading\n```\n\n## Testing\nRun focused verification checks.\n")
	writeFile(t, filepath.Join(root, "rules", "go.md"),
		"---\npaths:\n  - \"**/*.go\"\n---\n## Style\nKeep Go functions short and clear.\n")
	m := instruction.DefaultManifest()
	m.Triggers = []instruction.Trigger{{Commands: []string{"go test"}, Sections: []instruction.SectionID{"CLAUDE.md#Testing"}}}
	idx, err := instruction.Open(ctx, root, dbPath, m)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = idx.Close() }()
	if first, err := idx.Build(ctx); err != nil || first.Files != 2 || first.Read != 2 || first.Sections != 3 {
		t.Fatalf("first Build = (%+v, %v), want 2 files, 2 read, 3 sections", first, err)
	}
	if second, err := idx.Build(ctx); err != nil || second.Unchanged != 2 || second.Read != 0 {
		t.Fatalf("second Build = (%+v, %v), want 2 unchanged, 0 read", second, err)
	}
	ro, err := instruction.OpenReadOnly(ctx, dbPath, m)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()
	lex, err := ro.Select(ctx, instruction.Request{For: instruction.ForPrompt, Text: "verification", Budget: &instruction.Budget{Bytes: 90}})
	if err != nil || len(lex.Hits) != 1 || lex.UsedBytes > 90 || !strings.Contains(lex.Block, "<system-guidance>") {
		t.Fatalf("lexical Select = (%+v, %v)", lex, err)
	}
	if byPath, err := ro.Select(ctx, instruction.Request{For: instruction.ForPath, Paths: []string{"internal/app/main.go"}}); err != nil || len(byPath.Hits) != 1 || byPath.Hits[0].Reason != "path" {
		t.Fatalf("path Select = (%+v, %v)", byPath, err)
	}
	if byCmd, err := ro.Select(ctx, instruction.Request{For: instruction.ForCommand, Command: "go test ./..."}); err != nil || len(byCmd.Hits) != 1 || byCmd.Hits[0].Reason != "trigger" {
		t.Fatalf("command Select = (%+v, %v)", byCmd, err)
	}
	if _, err := ro.Select(ctx, instruction.Request{For: instruction.ForPrompt, Budget: &instruction.Budget{Bytes: -1}}); err == nil {
		t.Error("expected error for negative request budget")
	}
	if wrong, err := instruction.Open(ctx, t.TempDir(), dbPath, m); err == nil {
		_ = wrong.Close()
		t.Error("expected error when opening database with a different root")
	}
}
