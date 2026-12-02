package instruction

import (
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
