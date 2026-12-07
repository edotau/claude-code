package instruction_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/tools/instruction"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestLoadManifestValidation(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.json")
	writeFile(t, valid, `{"schema":2,"enabled":true,"triggers":[{"commands":["go test"],"sections":["CLAUDE.md#Testing"]}]}`)
	m, err := instruction.LoadManifest(valid)
	if err != nil || m.Schema != 2 || !m.Enabled || len(m.Triggers) != 1 {
		t.Fatalf("LoadManifest valid = (%+v, %v)", m, err)
	}
	badCases := map[string]string{
		"wrong_schema": `{"schema":1}`,
		"neg_budget":   `{"schema":2,"budgets":{"prompt":{"bytes":-1}}}`,
		"bad_tier":     `{"schema":2,"sources":[{"glob":"rules/*.md","tier":"bogus"}]}`,
		"bad_glob":     `{"schema":2,"sources":[{"glob":"["}]}`,
		"empty_cmd":    `{"schema":2,"triggers":[{"commands":[""],"sections":["x"]}]}`,
	}
	for name, body := range badCases {
		p := filepath.Join(dir, name+".json")
		writeFile(t, p, body)
		if _, err := instruction.LoadManifest(p); err == nil {
			t.Errorf("LoadManifest(%s) succeeded, want error", name)
		}
	}
}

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
