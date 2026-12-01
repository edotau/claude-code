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
	for _, want := range []string{BlockHeader, "rules/harness/go.md", "skills/golang/SKILL.md"} {
		if !strings.Contains(block, want) {
			t.Errorf("block missing %q:\n%s", want, block)
		}
	}
	for _, deny := range []string{"skills/general/SKILL.md", "rules/harness/bare.md"} {
		if strings.Contains(block, deny) {
			t.Errorf("block matched unrelated %q:\n%s", deny, block)
		}
	}
	// Repeating Block on an already-indexed prompt (even with a trailing retry note) is a no-op.
	if again, err := Block(root, root, prompt+block+"\nRetry note."); err != nil || again != "" {
		t.Errorf("second Block = %q, %v; want empty, nil", again, err)
	}
}

func TestMatchingUsesWhenOrMatchedGlob(t *testing.T) {
	root := seedIndexFixture(t)
	sub := filepath.Join(root, "internal", "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	rows, err := Build(root)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Chdir(sub)
	cases := []struct {
		name, owned, dir, wantNeed string
		wantLen                    int
	}{
		{"subdir", "a.go", sub, "internal/**/*.go (writing or editing harness Go code)", 2},
		{"repo-rel from subdir", "internal/pkg/a.go", sub, "internal/**/*.go (writing or editing harness Go code)", 2},
		{"relative workdir", "a.go", ".", "internal/**/*.go (writing or editing harness Go code)", 2},
		{"bare matched glob", "scripts/run.sh", root, "scripts/*.sh", 1},
	}
	for _, tc := range cases {
		if m := Matching(rows, []string{tc.owned}, tc.dir); len(m) != tc.wantLen || m[0].Need != tc.wantNeed {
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

func TestMatchingKeepsBothSubdirCandidates(t *testing.T) {
	root := seedIndexFixture(t)
	sub := filepath.Join(root, "internal", "pkg")
	for _, p := range []string{filepath.Join(root, ".git"), filepath.Join(sub, "scripts"), filepath.Join(root, "scripts")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(sub, "scripts", "run.sh"), filepath.Join(root, "scripts", "run.sh")} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	built, err := Build(root)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if m := Matching(built, []string{"scripts/run.sh"}, sub); len(m) != 1 || m[0].Need != "scripts/*.sh" {
		t.Errorf("ambiguous subdir Matching = %+v; want scripts/*.sh", m)
	}
	// Absolute path under a subdir matches only relative to the repo root, never workdir-relative scripts/*.sh.
	absNested := filepath.Join(sub, "scripts", "run.sh")
	if m := Matching(built, []string{absNested}, sub); len(m) != 0 {
		t.Errorf("absolute subdir Matching(%q) = %+v; want empty", absNested, m)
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
		block, err := Block(root, root, prompt)
		if err != nil || !strings.Contains(block, "rules/harness/go.md") {
			t.Errorf("Block(%q) = %q, %v; want generated block", prompt, block, err)
		}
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
