package skilldoc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRosterCapturesSystemPromptAndStripsRelay(t *testing.T) {
	raw := []byte("---\nname: claude\ndescription: General worker\nmodel: sonnet\ndisallowedTools: [Agent]\n---\n# claude\n\n## Role\nDo the work.\n\n## Relay Dispatch\nNever self-relay.\n\n## Don't\nStay in scope.\n")
	entry, err := ParseRoster("agents/claude.md", raw)
	if err != nil {
		t.Fatalf("ParseRoster: %v", err)
	}
	if entry.Name != "claude" || !strings.Contains(entry.SystemPrompt, "## Relay Dispatch") {
		t.Fatalf("entry = %+v", entry)
	}
	stripped := StripRelaySection(entry.SystemPrompt)
	if strings.Contains(stripped, "Never self-relay") || !strings.Contains(stripped, "## Don't") || !strings.Contains(stripped, "Do the work.") {
		t.Fatalf("StripRelaySection = %q", stripped)
	}

	dir := t.TempDir()
	for name, body := range map[string]string{
		"Explore.md":  "---\nname: Explore\ndescription: Scout\nmodel: haiku\nreadOnly: true\n---\nRead only scout.\n",
		"opencode.md": "---\nname: opencode\ndescription: Wrapper\nomitClaudeMd: true\n---\nForward via CLI.\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entries, errs := LoadRoster(dir)
	if len(errs) != 0 || len(entries) != 2 {
		t.Fatalf("LoadRoster = (%+v, %v)", entries, errs)
	}
	if entries[0].Name != "Explore" || entries[0].SystemPrompt != "Read only scout." {
		t.Fatalf("Explore entry = %+v", entries[0])
	}
	if entries[1].Name != "opencode" || !entries[1].OmitClaudeMd || entries[1].SystemPrompt != "Forward via CLI." {
		t.Fatalf("opencode entry = %+v", entries[1])
	}
}
