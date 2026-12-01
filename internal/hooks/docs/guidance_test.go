package docs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/hooks/core"
)

func TestGuidanceHooksAdvisoryAndDedup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	pyRule := filepath.Join(root, "rules", "software", "python", "coding-style.md")
	if err := os.MkdirAll(filepath.Dir(pyRule), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pyRule, []byte("---\nwhen: writing Python code\npaths:\n  - \"**/*.py\"\n---\n# Python\n\n## Naming\nNever prefix variables with leading underscore.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := instruction.RebuildDB(root, true); err != nil {
		t.Fatalf("RebuildDB: %v", err)
	}
	// First PreToolUse edit on a .py file injects the unseen Python rule (advisory only).
	editIn := core.ParseInput(strings.NewReader(`{"session_id":"sess-guidance-1","cwd":` + `"` + root + `"` + `,"tool_name":"Edit","tool_input":{"file_path":"` + filepath.Join(root, "app.py") + `"}}`))
	first := GuidancePath(editIn)
	if first.Decision == core.Block {
		t.Fatalf("GuidancePath must never block: %+v", first)
	}
	if !strings.Contains(first.Context, "Never prefix variables with leading underscore.") {
		t.Fatalf("GuidancePath missed Python rule: %q", first.Context)
	}
	// Second edit on another .py file in the same session deduplicates cleanly.
	if second := GuidancePath(editIn); second.Context != "" {
		t.Fatalf("second GuidancePath was not deduplicated: %q", second.Context)
	}
	// Prompt recall injects on a fresh session and skips slash commands.
	promptIn := core.ParseInput(strings.NewReader(`{"session_id":"sess-guidance-2","cwd":` + `"` + root + `"` + `,"prompt":"check python naming underscore rule"}`))
	pr := GuidanceRecall(promptIn)
	if pr.Decision == core.Block || !strings.Contains(pr.Context, instruction.GuidanceOpenTag) {
		t.Fatalf("GuidanceRecall failed: %+v", pr)
	}
	slashIn := core.ParseInput(strings.NewReader(`{"session_id":"sess-guidance-3","cwd":` + `"` + root + `"` + `,"prompt":"/help"}`))
	if sr := GuidanceRecall(slashIn); sr.Context != "" {
		t.Fatalf("GuidanceRecall should skip slash commands: %q", sr.Context)
	}
}
