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
		"CLAUDE.md":                      "# Root\n",
		"rules/harness/go.md":            "---\nwhen: writing or editing harness Go code\npaths:\n  - \"internal/**/*.go\"\n  - \"cmd/**\"\n---\n# Go\n",
		"rules/harness/bare.md":          "---\npaths:\n  - \"other/*.txt\"\n  - \"scripts/*.sh\"\n---\n# Bare\n",
		"docs/reference/hook-details.md": "---\nwhen: inspecting safety-scan or dispatch hook mechanics\npaths:\n  - \"internal/hooks/**\"\n---\n# Hook Details\n",
		"skills/golang/SKILL.md":         "---\nname: golang\ndescription: Go gotchas and design.\nmetadata:\n  paths: \"**/*.go\"\n---\n# Go\n",
		"skills/general/SKILL.md":        "---\nname: general\ndescription: General research.\n---\n# General\n",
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
	// Repeating Block on an already-indexed prompt is a no-op.
	if again, err := Block(root, root, prompt+block); err != nil || again != "" {
		t.Errorf("second Block = %q, %v; want empty, nil", again, err)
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

func TestRefRowsIndexAndScopeToHarness(t *testing.T) {
	root := seedIndexFixture(t)
	block, err := Block(root, root, "Owns: internal/hooks/a.go\n\nFix hook.")
	if err != nil || !strings.Contains(block, "docs/reference/hook-details.md") {
		t.Fatalf("harness Block = %q, %v; want docs/reference/hook-details.md", block, err)
	}
	extBlock, err := Block(root, t.TempDir(), "Owns: internal/hooks/a.go\n\nFix hook.")
	if err != nil || strings.Contains(extBlock, "docs/reference/hook-details.md") {
		t.Errorf("external Block leaked harness ref: %q, %v", extBlock, err)
	}
	rows, err := Build(root)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if md := Markdown(root, rows); !strings.Contains(md, "## Reference docs") || !strings.Contains(md, "docs/reference/hook-details.md") {
		t.Errorf("Markdown missing Reference docs section:\n%s", md)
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

func TestBlockScopesHarnessRulesByCheckoutRoot(t *testing.T) {
	root := seedIndexFixture(t)
	external := t.TempDir()
	block, err := Block(root, external, "Owns: internal/pkg/a.go\n\nFix bug.")
	if err != nil {
		t.Fatalf("Block(external): %v", err)
	}
	if strings.Contains(block, "rules/harness/go.md") || !strings.Contains(block, "skills/golang/SKILL.md") {
		t.Errorf("external repo Block = %q; want golang skill without harness rule", block)
	}
	// Separate harness worktree checked from a nested subdir still finds relays.json at checkout root.
	wt := t.TempDir()
	marker := filepath.Join(wt, "internal", "assets", "agent", "relays.json")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("[]"), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(wt, "internal", "pkg")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if wtBlock, err := Block(root, nested, "Owns: internal/pkg/a.go\n\nFix bug."); err != nil || !strings.Contains(wtBlock, "rules/harness/go.md") {
		t.Errorf("nested worktree Block = %q, %v; want harness rule", wtBlock, err)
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

func TestHarnessRootFindsNearestCheckout(t *testing.T) {
	wt := t.TempDir()
	nested := filepath.Join(wt, "internal", "dev")
	marker := filepath.Join(wt, "internal", "assets", "agent", "relays.json")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := HarnessRoot(nested); !ok || got != wt {
		t.Fatalf("HarnessRoot(%q) = %q, %v; want %q, true", nested, got, ok, wt)
	}
	if got, ok := HarnessRoot(t.TempDir()); ok {
		t.Fatalf("HarnessRoot(non-harness) = %q, true; want false", got)
	}
}
