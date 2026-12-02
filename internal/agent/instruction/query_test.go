package instruction

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// A prompt-time search skips the content check on an unchanged stamp and still picks up an edited or added source.
func TestSearchPicksUpSourceEdits(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, "internal/assets/agent/relays.json", "[]\n")
	writeRel(t, root, ManifestRelPath, "{\"version\":1}\n") // without a manifest or db a search never builds one
	writeRel(t, root, "skills/alpha/SKILL.md", "---\nname: alpha\ndescription: Quokka care.\n---\n# Alpha\n\n## Quokka handling\nFeed the quokka first.\n")
	find := func(prompt string) string {
		t.Helper()
		hits, err := QueryPrompt(root, root, prompt, nil, nil)
		if err != nil {
			t.Fatalf("QueryPrompt(%q): %v", prompt, err)
		}
		var b strings.Builder
		for _, h := range hits {
			b.WriteString(h.Body)
		}
		return b.String()
	}
	if got := find("quokka handling steps"); !strings.Contains(got, "Feed the quokka first.") {
		t.Fatalf("first search = %q, want the quokka section", got)
	}
	m, mHash, _ := LoadManifest(root)
	want, _ := sourceStamp(root, m, mHash)
	if _, got, at := dbMeta(DBPath(root)); got != want || !stampFresh(at) {
		t.Fatalf("stored stamp = %q at %q, want the fresh source stamp %q the next search can trust", got, at, want)
	}
	assertStampFastPath(t, root, find)
	writeRel(t, root, "skills/alpha/SKILL.md", "---\nname: alpha\ndescription: Quokka care.\n---\n# Alpha\n\n## Quokka handling\nFeed the quokka second, after the wombat.\n")
	writeRel(t, root, "skills/beta/SKILL.md", "---\nname: beta\ndescription: Numbat care.\n---\n# Beta\n\n## Numbat schedule\nNumbats wake at dawn.\n")
	if got := find("quokka handling steps"); !strings.Contains(got, "after the wombat") {
		t.Errorf("search after an edit = %q, want the edited body", got)
	}
	if got := find("numbat schedule today"); !strings.Contains(got, "Numbats wake at dawn.") {
		t.Errorf("search after an added file = %q, want the new section", got)
	}
}

// assertStampFastPath makes a same-size, same-mtime edit: served from the index until the stamp expires, then found.
func assertStampFastPath(t *testing.T, root string, find func(string) string) {
	t.Helper()
	alpha := filepath.Join(root, "skills", "alpha", "SKILL.md")
	info, err := os.Stat(alpha)
	if err != nil {
		t.Fatal(err)
	}
	writeRel(t, root, "skills/alpha/SKILL.md", "---\nname: alpha\ndescription: Quokka care.\n---\n# Alpha\n\n## Quokka handling\nFeed the quokka FIRST.\n")
	if err := os.Chtimes(alpha, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := find("quokka handling steps"); !strings.Contains(got, "quokka first.") {
		t.Fatalf("search on an unchanged stamp = %q, want the indexed text (content check skipped)", got)
	}
	ttl := stampTTL
	stampTTL = 0
	got := find("quokka handling steps")
	stampTTL = ttl
	if !strings.Contains(got, "quokka FIRST.") {
		t.Fatalf("search after the stamp expired = %q, want the content check to find the edit", got)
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

// benchRoot is a temp root holding this checkout's tracked manifest, rules, skills and language reference, indexed.
func benchRoot(b testing.TB) string {
	b.Helper()
	src, root := filepath.Join("..", "..", ".."), b.TempDir()
	cmd := exec.Command("git", "ls-files", "-z", "--", "rules", "skills", "docs/reference", "internal/assets/agent")
	cmd.Dir = src
	out, err := cmd.Output()
	if err != nil {
		b.Skipf("git ls-files: %v", err) // an untracked local skill must never change the fixture
	}
	for rel := range strings.SplitSeq(strings.TrimRight(string(out), "\x00"), "\x00") {
		data, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(rel)))
		if err != nil {
			b.Fatalf("read %s: %v", rel, err)
		}
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			b.Fatal(err)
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

// BenchmarkSearchPath is one edit-time recall for a Python file on the real corpus.
func BenchmarkSearchPath(b *testing.B) {
	root := benchRoot(b)
	edited := []string{filepath.Join(root, "tools", "report.py")}
	b.ReportAllocs()
	for b.Loop() {
		if hits, err := QueryPath(root, root, edited, nil, false); err != nil || len(hits) == 0 {
			b.Fatalf("QueryPath = %d hits, %v; want the Python section", len(hits), err)
		}
	}
}

// BenchmarkRefreshUnchanged is the full content check: paid when the source stamp moved, and by `index --write`.
func BenchmarkRefreshUnchanged(b *testing.B) {
	root := benchRoot(b)
	b.ReportAllocs()
	for b.Loop() {
		if stats, err := RebuildDB(root, false); err != nil || stats.Rebuilt {
			b.Fatalf("RebuildDB = %+v, %v; want an unchanged index", stats, err)
		}
	}
}

// The ranking corpus: a prompt and the file whose section must come back; "" marks a prompt that names no topic.
var rankCorpus = []struct{ prompt, want string }{
	{"commit the change and push to origin main after the audit passes", "rules/workflow-tree.md"},
	{"the land test failed in the memory package; fix the worktree lane and rerun the review loop", "rules/workflow-tree.md"},
	{"set a vault secret for a databricks profile and restart the proxy", "rules/credentials-proxy.md"},
	{"add a new hook on PreToolUse and measure its p95 before and after", "rules/hooks.md"},
	{"dispatch leaves to pi with disjoint owned files and write a brief for each", "skills/subagent-workflows/"},
	{"search the web for the latest tailscale funnel docs", "skills/tailscale/"},
	{"what did we decide about the memory bank archive and how recall treats it", "rules/persistent-memory.md"},
	{"edit settings.json to add a permission rule for bash", "rules/settings-management.md"},
	{"write a go test for the parser and run it once", "rules/testing-guidelines.md"},
	{"add a provider and pick the default model for codex", "rules/providers.md"},
	{"update the plan file and move the report into the right docs folder", "rules/documentation.md"},
	{"thanks that looks good, go ahead and continue with the next one", ""},
	{"yes and yes", ""},
}

// Every topical prompt recalls its file within the prompt budget, and a prompt naming no topic recalls nothing.
func TestRankingCorpus(t *testing.T) {
	root := benchRoot(t)
	sections := 0
	for _, c := range rankCorpus {
		hits, err := QueryPrompt(root, root, c.prompt, nil, nil)
		if err != nil {
			t.Fatalf("QueryPrompt(%q): %v", c.prompt, err)
		}
		if c.want == "" {
			if len(hits) != 0 {
				t.Errorf("%q names no topic but recalled %d section(s), first %s", c.prompt, len(hits), hits[0].Key())
			}
			continue
		}
		sections += len(hits)
		if !slices.ContainsFunc(hits, func(h Hit) bool { return strings.HasPrefix(h.File, c.want) }) {
			t.Errorf("%q did not recall %s; got %d section(s)", c.prompt, c.want, len(hits))
		}
	}
	if mean := float64(sections) / 11; mean > 4 {
		t.Errorf("mean sections per topical prompt = %.1f, want at most 4", mean)
	}
}

// BenchmarkCommandNoTrigger is what every shell command pays when no manifest trigger names it.
func BenchmarkCommandNoTrigger(b *testing.B) {
	root := benchRoot(b)
	b.ReportAllocs()
	for b.Loop() {
		if hits, err := QueryCommand(root, root, "rtk ls -la internal && rtk git status --short", nil); err != nil || len(hits) != 0 {
			b.Fatalf("QueryCommand = %d hits, %v; want none", len(hits), err)
		}
	}
}

// A trigger fires on its command however the shell line wraps it, and on nothing that merely mentions it.
func TestCommandTriggers(t *testing.T) {
	root := benchRoot(t)
	for cmd, want := range map[string]string{
		"git commit -m x":                           "rules/workflow-tree.md#LAST-MILE",
		"cd /tmp && rtk git -C /r commit -q -am y":  "rules/workflow-tree.md#LAST-MILE",
		"FOO=1 go test ./internal/x 2>&1 | tail -3": "rules/testing-guidelines.md#Live first, then tests",
		"echo git commit":                           "",
		"echo 'example; go test ./...'":             "",
		"git 'commit --help'":                       "",
		"go test ./x && git commit -m y":            "rules/workflow-tree.md#LAST-MILE",
		`git -C "/tmp/my repo" commit -m x`:         "rules/workflow-tree.md#LAST-MILE",
		"rtk bypass git push origin main":           "rules/workflow-tree.md#LAST-MILE",
		"git status --short":                        "",
		"gofmt -l . ; ls":                           "",
	} {
		hits, err := QueryCommand(root, root, cmd, nil)
		if err != nil {
			t.Fatalf("QueryCommand(%q): %v", cmd, err)
		}
		got := ""
		if len(hits) > 0 {
			got = hits[0].Key()
		}
		if got != want || len(hits) > 1 && !strings.Contains(cmd, "&&") {
			t.Errorf("QueryCommand(%q) = %q (%d hits), want %q", cmd, got, len(hits), want)
		}
	}
	if hits, _ := QueryCommand(root, root, "git commit -m x", map[string]bool{"rules/workflow-tree.md#LAST-MILE": true}); len(hits) != 0 {
		t.Errorf("a section the session has seen came back: %v", hits[0].Key())
	}
}
