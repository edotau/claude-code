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

func TestCheckPlans(t *testing.T) {
	cleanRoot := t.TempDir()
	writeDoc(t, filepath.Join(cleanRoot, "plans", "README.md"), "# Plans\n- [Valid](2026-06-01-valid.md)\n")
	writeDoc(t, filepath.Join(cleanRoot, "plans", "2026-06-01-valid.md"),
		"---\ntitle: valid\n---\n- [ ] D1 Gate\n- [ ] 1.1 First\n- [ ] 1.2 Second\n"+
			"```yaml\nafter: [1.1]\ngates: [D1]\n```\nSee [index](README.md).\n")
	if findings, err := analyze.CheckPlans(cleanRoot, "plans"); err != nil || len(findings) != 0 {
		t.Fatalf("clean CheckPlans = (%+v, %v), want empty nil", findings, err)
	}

	badRoot := t.TempDir()
	writeDoc(t, filepath.Join(badRoot, "plans", "README.md"), "# Plans\n- [Stale](2026-06-02-gone.md)\n")
	writeDoc(t, filepath.Join(badRoot, "plans", "bad_name.md"),
		"- [ ] 1.1 First\n- [ ] 1.1 Dup\n```yaml\nafter: [9.9]\ngates: [D9]\n```\n")
	findings, err := analyze.CheckPlans(badRoot, "plans")
	if err != nil {
		t.Fatalf("bad CheckPlans: %v", err)
	}
	var rules []string
	for _, f := range findings {
		if filepath.IsAbs(f.File) {
			t.Errorf("finding path %q should be repo-relative", f.File)
		}
		rules = append(rules, f.Rule)
	}
	wantRules := []string{
		"plan-index-stale", "plan-name", "plan-index-unlisted",
		"plan-task-duplicate", "plan-after", "plan-gates",
	}
	for _, want := range wantRules {
		if !slices.Contains(rules, want) {
			t.Errorf("missing rule %q in %v", want, rules)
		}
	}
	if _, err := analyze.CheckPlans(badRoot, "no-such-dir"); err == nil {
		t.Error("expected error for missing plans directory")
	}
	tool := analyze.NewCheckPlansTool()
	if out, err := tool.Call(context.Background(), map[string]any{"root": cleanRoot, "plans_dir": "plans"}); err != nil || out["count"].(float64) != 0 {
		t.Fatalf("CheckPlansTool = (%v, %v)", out, err)
	}
}
