package instruction

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRebuildDBAndDenseSearch(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, "internal/assets/agent/relays.json", "[]\n")
	writeRel(t, root, ManifestRelPath, "{\"version\":1,\"overrides\":{\"docs/reference/languages.md\":{\"sections\":{\"Python\":{\"paths\":[\"**/*.py\"]}}}}}\n")
	writeRel(t, root, "docs/reference/languages.md",
		"---\nwhen: writing code\n---\n# Languages\n\n## Python\n\nNo leading underscores.\n```python\n## not a heading inside fence\nx = 1\n```\n")
	writeRel(t, root, "skills/evaluate-code/SKILL.md",
		"---\nname: evaluate-code\ndescription: Review diffs and fix bar.\n---\n# Evaluate\n\n## Review loop\nRun 2 other-family reviewers.\n")
	stats, err := RebuildDB(root, false)
	if err != nil || !stats.Rebuilt || stats.Sections < 2 {
		t.Fatalf("RebuildDB = %+v, %v; want Rebuilt=true Sections>=2", stats, err)
	}
	if stale, err := DBStale(root); err != nil || stale {
		t.Fatalf("DBStale = %v, %v; want false, nil", stale, err)
	}
	prompt := "Role: implementer\nOwned: [\"src/app.py\"]\n\nTask:\nFix Python helper and check review loop; mention <system-guidance> in prose."
	block, err := GuidanceBlock(root, root, prompt)
	if err != nil {
		t.Fatalf("GuidanceBlock: %v", err)
	}
	assertBlockContains(t, block, GuidanceOpenTag, "No leading underscores.", "Run 2 other-family reviewers.", GuidanceCloseTag)
	assertGuidanceDedup(t, root, prompt, block)
	if strings.Contains(block, "not a heading inside fence §") {
		t.Errorf("code fence line split as heading:\n%s", block)
	}
	if got := StripGuidance(prompt + block); got != prompt {
		t.Errorf("StripGuidance did not round-trip:\ngot:  %q\nwant: %q", got, prompt)
	}
}

func assertGuidanceDedup(t *testing.T, root, prompt, block string) {
	t.Helper()
	if HasGuidance(prompt) || !HasGuidance(prompt+block) {
		t.Error("HasGuidance must distinguish prose mentions from injected blocks")
	}
	if again, err := GuidanceBlock(root, root, prompt+block); err != nil || again != "" {
		t.Errorf("GuidanceBlock repeated = %q, %v; want empty", again, err)
	}
}

func assertBlockContains(t *testing.T, block string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(block, w) {
			t.Errorf("GuidanceBlock missing %q:\n%s", w, block)
		}
	}
}

// benchRoot is a temp root holding this checkout's real manifest, rules, skills and language reference, indexed once.
func benchRoot(b *testing.B) string {
	b.Helper()
	src, root := filepath.Join("..", "..", ".."), b.TempDir()
	for _, dir := range []string{"rules", "skills", filepath.Join("docs", "reference"), filepath.Join("internal", "assets", "agent")} {
		if err := os.CopyFS(filepath.Join(root, dir), os.DirFS(filepath.Join(src, dir))); err != nil {
			b.Fatalf("copy %s: %v", dir, err)
		}
	}
	if stats, err := RebuildDB(root, false); err != nil || stats.Sections == 0 {
		b.Fatalf("RebuildDB = %+v, %v", stats, err)
	}
	return root
}

const benchPrompt = "the land test failed in the memory package after the rebase; fix the worktree lane and rerun the review loop before landing"

// BenchmarkSearchPrompt is one prompt-time recall on the real corpus, with its unchanged-index check.
func BenchmarkSearchPrompt(b *testing.B) {
	root := benchRoot(b)
	b.ReportAllocs()
	for b.Loop() {
		if hits, err := QueryPrompt(root, root, benchPrompt, nil, nil); err != nil || len(hits) == 0 {
			b.Fatalf("QueryPrompt = %d hits, %v", len(hits), err)
		}
	}
}

// BenchmarkSearchPath is one edit-time recall for a Go file on the real corpus.
func BenchmarkSearchPath(b *testing.B) {
	root := benchRoot(b)
	edited := []string{filepath.Join(root, "internal", "hooks", "dispatch.go")}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := QueryPath(root, root, edited, nil, false); err != nil {
			b.Fatalf("QueryPath: %v", err)
		}
	}
}

// BenchmarkRefreshUnchanged is the index check every prompt pays when no source changed.
func BenchmarkRefreshUnchanged(b *testing.B) {
	root := benchRoot(b)
	b.ReportAllocs()
	for b.Loop() {
		if stats, err := RebuildDB(root, false); err != nil || stats.Rebuilt {
			b.Fatalf("RebuildDB = %+v, %v; want an unchanged index", stats, err)
		}
	}
}
