package analyze_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/tools/analyze"
)

func writeDoc(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestCheckMarkdown(t *testing.T) {
	// Empty PATH keeps CheckMarkdown on built-in checks without invoking an external mdsmith binary.
	t.Setenv("PATH", t.TempDir())
	root := t.TempDir()
	writeDoc(t, filepath.Join(root, "target.md"), "# Target\n")
	writeDoc(t, filepath.Join(root, "ok.md"),
		"---\ntitle: ok\n---\nSee [target](target.md).\n```md\n[ignored](missing.md)\n```\n")
	writeDoc(t, filepath.Join(root, "unclosed.md"), "---\ntitle: broken\n")
	writeDoc(t, filepath.Join(root, "badlink.md"), "Broken [link](missing.md).\n")

	findings, err := analyze.CheckMarkdown(context.Background(), root, nil, "")
	if err != nil {
		t.Fatalf("CheckMarkdown: %v", err)
	}
	var rules []string
	for _, f := range findings {
		if strings.HasSuffix(f.File, "ok.md") {
			t.Fatalf("unexpected finding for ok.md: %+v", f)
		}
		rules = append(rules, f.Rule)
	}
	for _, want := range []string{"markdown-frontmatter", "markdown-link", "mdsmith-unavailable"} {
		if !slices.Contains(rules, want) {
			t.Errorf("missing rule %q in %v", want, rules)
		}
	}
	if _, err := analyze.CheckMarkdown(context.Background(), root, []string{"missing.md"}, ""); err == nil {
		t.Error("expected error for nonexistent Markdown path")
	}
	tool := analyze.NewCheckMarkdownTool()
	if out, err := tool.Call(context.Background(), map[string]any{"root": root}); err != nil || out["count"].(float64) < 2 {
		t.Fatalf("CheckMarkdownTool = (%v, %v)", out, err)
	}
}
