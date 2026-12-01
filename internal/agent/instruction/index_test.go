package instruction

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/dev/mdlint"
)

// A wrapped indented line keeps its indent on every row and a bullet's continuation aligns under its text.
func TestWrapProseKeepsIndent(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 40))
	for _, prefix := range []string{"   ", "- "} {
		lines := strings.Split(wrapProse(prefix+long), "\n")
		if len(lines) < 2 {
			t.Fatalf("%q: not wrapped: %q", prefix, lines)
		}
		for i, l := range lines {
			if len([]rune(l)) > mdlint.Width || !strings.HasPrefix(l, strings.Repeat(" ", len(prefix))) && (i > 0 || l[:2] != prefix) {
				t.Errorf("%q line %d lost its indent or overran: %q", prefix, i, l)
			}
		}
	}
}

// Frontmatter, fenced code and table rows pass through unwrapped.
func TestWrapProseLeavesVerbatim(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 40))
	body := "---\nname: " + long + "\n---\n```\n   " + long + "\n```\n| " + long + " |"
	if got := wrapProse(body); got != body {
		t.Errorf("wrapProse rewrapped verbatim lines:\n%s", got)
	}
}

func seedIndexFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"CLAUDE.md":               "# Root\n",
		"rules/harness/go.md":     "---\nwhen: writing or editing harness Go code\npaths:\n  - \"internal/**/*.go\"\n  - \"cmd/**\"\n---\n# Go\n",
		"rules/harness/bare.md":   "---\npaths:\n  - \"other/*.txt\"\n  - \"scripts/*.sh\"\n---\n# Bare\n",
		"skills/golang/SKILL.md":  "---\nname: golang\ndescription: Go gotchas and design.\nmetadata:\n  paths: \"**/*.go\"\n---\n# Go\n",
		"skills/general/SKILL.md": "---\nname: general\ndescription: General research.\n---\n# General\n",
	}
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestBlockMatchesRuleWhenAndSkillPaths(t *testing.T) {
	root := seedIndexFixture(t)
	prompt := "Owns: internal/pkg/a.go\n\nFix bug."
	block, err := Block(root, root, prompt)
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	for _, want := range []string{BlockHeader, "rules/harness/go.md", "skill golang", "skills/golang/SKILL.md"} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
	for _, deny := range []string{"skills/general/SKILL.md", "rules/harness/bare.md"} {
		if strings.Contains(block, deny) {
			t.Errorf("block matched unrelated %q:\n%s", deny, block)
		}
	}
	// Attach replaces a stale generated block when ownership changes on retry.
	retried := strings.Replace(prompt+block+"\nRetry note.", "internal/pkg/a.go", "scripts/run.sh", 1)
	updated, err := Attach(root, root, retried)
	if err != nil || !strings.Contains(updated, "rules/harness/bare.md") || strings.Contains(updated, "rules/harness/go.md") {
		t.Errorf("Attach(retry) = %q, %v; want stale go.md replaced by bare.md", updated, err)
	}
}

func TestMatchingUsesWhenOrMatchedGlob(t *testing.T) {
	root := seedIndexFixture(t)
	rows, err := Build(root)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	cases := []struct {
		name, owned, wantNeed string
		wantLen               int
	}{
		{"relative", "internal/pkg/a.go", "internal/**/*.go (writing or editing harness Go code)", 2},
		{"absolute", filepath.Join(root, "internal/pkg/a.go"), "internal/**/*.go (writing or editing harness Go code)", 2},
		{"bare matched glob", "scripts/run.sh", "scripts/*.sh", 1},
	}
	for _, tc := range cases {
		if m := Matching(rows, []string{tc.owned}, root); len(m) != tc.wantLen || m[0].Need != tc.wantNeed {
			t.Errorf("%s: Matching = %+v; want len %d, need %q", tc.name, m, tc.wantLen, tc.wantNeed)
		}
	}
}

func TestMatchingReservesSkillSlots(t *testing.T) {
	var rows []Row
	for i := range 14 {
		rows = append(rows, Row{Kind: KindRule, Need: "r", File: filepath.Join("/r", string(rune('a'+i))+".md"), Globs: []string{"**/*.go"}})
	}
	for i := range 6 {
		rows = append(rows, Row{Kind: KindSkill, Need: "s", File: filepath.Join("/s", string(rune('a'+i))+".md"), Globs: []string{"**/*.go"}})
	}
	got := Matching(rows, []string{"pkg/a.go"}, "")
	if len(got) != 16 || got[11].Kind != KindRule || got[12].Kind != KindSkill {
		t.Fatalf("Matching = %d rows; want 12 rules + 4 skills", len(got))
	}
}

func TestLineRespectsWidthAndHandlesLongPaths(t *testing.T) {
	short := Line(Row{Need: strings.Repeat("word ", 30), File: "/tmp/a.md"})
	if n := utf8.RuneCountInString(short); n > 118 {
		t.Errorf("short-path Line runes = %d > 118: %q", n, short)
	}
	longPath := "/" + strings.Repeat("dir/", 30) + "rule.md"
	if got := Line(Row{Need: "anything", File: longPath}); got != "Read "+longPath {
		t.Errorf("long-path Line = %q, want %q", got, "Read "+longPath)
	}
}

func TestBlockIgnoresManualIndexHeadings(t *testing.T) {
	root := seedIndexFixture(t)
	cases := []string{
		"Owns: internal/pkg/a.go" + BlockHeader,
		"Owns: internal/pkg/a.go" + BlockHeader + "- unrelated manual note\n",
		"Owns: internal/pkg/a.go" + BlockHeader + "- quoted note\n\nMore prose.",
	}
	for _, prompt := range cases {
		first, err := Attach(root, root, prompt)
		if err != nil || !strings.Contains(first, "rules/harness/go.md") {
			t.Errorf("Attach#1(%q) = %q, %v; want generated block", prompt, first, err)
		}
		// A second Attach must preserve all original prose (including an orphaned BlockHeader).
		second, err := Attach(root, root, first)
		if err != nil || second != first || !strings.HasPrefix(second, prompt) {
			t.Errorf("Attach#2 corrupted prose:\nfirst:  %q\nsecond: %q\nerr:    %v", first, second, err)
		}
	}
}

func TestBlockSkipsHarnessRulesInExternalRepos(t *testing.T) {
	root := seedIndexFixture(t)
	external := t.TempDir()
	block, err := Block(root, external, "Owns: internal/pkg/a.go\n\nFix bug.")
	if err != nil {
		t.Fatalf("Block: %v", err)
	}
	if strings.Contains(block, "rules/harness/go.md") {
		t.Errorf("external repo matched harness rule:\n%s", block)
	}
	if !strings.Contains(block, "skills/golang/SKILL.md") {
		t.Errorf("external repo missed global skill:\n%s", block)
	}
}

func TestMarkdownRendersWhenAndSkillPaths(t *testing.T) {
	root := seedIndexFixture(t)
	rows, err := Build(root)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	md := Markdown(root, rows)
	wants := []string{
		"| When | Paths | Read |",
		"| writing or editing harness Go code | `internal/**/*.go`, `cmd/**` |",
		"| `other/*.txt`, `scripts/*.sh` |",
		"| Skill | Paths | Use for |",
		"| `**/*.go` | Go gotchas and design. |",
		"| — | General research. |",
	}
	for _, want := range wants {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown missing %q:\n%s", want, md)
		}
	}
}
