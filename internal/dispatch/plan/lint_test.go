package plan_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/dispatch/plan"
)

func writePlanDoc(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPlans(t *testing.T) {
	cleanRoot := t.TempDir()
	writePlanDoc(t, filepath.Join(cleanRoot, "plans", "README.md"), "# Plans\n- [Valid](2026-06-01-valid.md)\n")
	writePlanDoc(t, filepath.Join(cleanRoot, "plans", "2026-06-01-valid.md"),
		"---\ntitle: valid\n---\n- [ ] D1 Gate\n- [ ] 1.1 First\n- [ ] 1.2 Second\n"+
			"```yaml\nafter: [1.1]\ngates: [D1]\n```\nSee [index](README.md).\n")
	if findings, err := plan.CheckPlans(cleanRoot, "plans"); err != nil || len(findings) != 0 {
		t.Fatalf("clean CheckPlans = (%+v, %v), want empty nil", findings, err)
	}

	badRoot := t.TempDir()
	writePlanDoc(t, filepath.Join(badRoot, "plans", "README.md"), "# Plans\n- [Stale](2026-06-02-gone.md)\n")
	writePlanDoc(t, filepath.Join(badRoot, "plans", "bad_name.md"),
		"- [ ] 1.1 First\n- [ ] 1.1 Dup\n```yaml\nafter: [9.9]\ngates: [D9]\n```\n")
	findings, err := plan.CheckPlans(badRoot, "plans")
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
	if _, err := plan.CheckPlans(badRoot, "no-such-dir"); err == nil {
		t.Error("expected error for missing plans directory")
	}
	tool := plan.NewCheckPlansTool()
	if out, err := tool.Call(context.Background(), map[string]any{"root": cleanRoot, "plans_dir": "plans"}); err != nil || out["count"].(float64) != 0 {
		t.Fatalf("CheckPlansTool = (%v, %v)", out, err)
	}
}
