package plans

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func wavesFile(t *testing.T, raw string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "plan")
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func launchedCount(t *testing.T, w Wave) int {
	t.Helper()
	launched := 0
	for _, task := range w.Tasks {
		if strings.HasSuffix(task.ID, ".V") {
			if !task.Manual {
				t.Fatal("verifier launched")
			}
			continue
		}
		if !task.Manual {
			launched++
		}
	}
	return launched
}

func TestWavesFixture(t *testing.T) {
	p, err := ParseWaves("testdata/waves_plan.md")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Waves) != 4 || len(p.Manual) != 1 {
		t.Fatalf("waves=%d baseline=%d", len(p.Waves), len(p.Manual))
	}
	if launched := launchedCount(t, p.Waves[1]); launched != 17 {
		t.Fatalf("wave 2 launched %d", launched)
	}
	if p.Waves[1].Verify == "" || !strings.Contains(p.Waves[0].Gate, "go build") {
		t.Fatal("lost table proof or gate")
	}
}

func TestWavesRefusals(t *testing.T) {
	first := "- [ ] Phase 1.1 — leaf: codex, Agent: codex — owns: internal/a.go\n"
	cases := []struct{ name, raw, id string }{
		{"duplicate", first + first, "Phase 1.1"},
		{"overlap", first + "- [ ] Phase 1.2 — leaf: codex, Agent: codex — owns: internal/a.go", "Phase 1.2"},
		{"directory", strings.ReplaceAll(first, "internal/a.go", "internal/") + "- [ ] Phase 1.2 — leaf: codex, Agent: codex — owns: internal/a.go", "Phase 1.2"},
		{"missing owns", "- [ ] Phase 1.3 — leaf: codex, Agent: codex", "Phase 1.3"},
		{"unknown", strings.Replace(first, "Agent: codex", "Agent: bogus", 1), "Phase 1.1"},
		{"table", first + "\n## Waves\n| Wave | Packages | Verify |\n| 1 | 1.2 | proof |", "Phase 1.1"},
		{"gate", first + "\n## Phases\n```bash\ngit commit -m bad\n```", "wave 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseWaves(wavesFile(t, c.raw))
			var refusal *WaveError
			if !errors.As(err, &refusal) || !strings.Contains(err.Error(), c.id) {
				t.Fatalf("want typed refusal for %s, got %v", c.id, err)
			}
		})
	}
}

func TestWavesDoneTaskSharesNothing(t *testing.T) {
	raw := "- [x] Phase 1.1 — leaf: claude, Agent: claude — owns: a.go (abc1234)\n" +
		"- [ ] Phase 1.2 — leaf: claude, Agent: claude — owns: a.go\n"
	if _, err := ParseWaves(wavesFile(t, raw)); err != nil {
		t.Fatalf("an open task sharing a ticked task's file: %v", err)
	}
}

func TestWavesOwnsNoneSharesNothing(t *testing.T) {
	none := "- [ ] Phase 1.%d — leaf: claude, Agent: claude — owns: none\n"
	if _, err := ParseWaves(wavesFile(t, fmt.Sprintf(none, 1)+fmt.Sprintf(none, 2))); err != nil {
		t.Fatalf("two owns: none tasks in one wave: %v", err)
	}
}

func TestWavesStruckWrappedTaskParses(t *testing.T) {
	raw := "- [ ] Phase 6.1 — leaf: claude, Agent: claude — owns: a.go\n" +
		"- [ ] ~~Phase 6.2 — old work — leaf: claude, Agent: claude —~~\n" +
		"  ~~Blocked by: 6.1 — verify: go test ./x — owns: b.go~~ — superseded\n"
	p, err := ParseWaves(wavesFile(t, raw))
	if err != nil {
		t.Fatalf("struck wrapped task: %v", err)
	}
	if got := p.Waves[0].Tasks[1]; got.Agent != "claude" || !got.Done {
		t.Fatalf("struck task = %+v", got)
	}
}

func TestWavesBlockedBy(t *testing.T) {
	task := func(id, blocked, own string) string {
		return "- [ ] Phase " + id + " — leaf: claude, Agent: claude" + blocked + " — owns: " + own + "\n"
	}
	ok := task("1.1", "", "a.go") + task("1.2", " — Blocked by: 1.1", "b.go") + task("1.3", ". Blocked by the B leaves", "c.go")
	p, err := ParseWaves(wavesFile(t, ok))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Waves[0].Tasks; !slices.Equal(got[1].BlockedBy, []string{"Phase 1.1"}) || got[2].BlockedText != "the B leaves" ||
		got[2].Agent != "claude" {
		t.Fatalf("blockers: %+v", got)
	}
	for name, raw := range map[string]string{
		"unknown": task("1.1", " — Blocked by: 1.9", "a.go"),
		"cycle":   task("1.1", " — Blocked by: 1.2", "a.go") + task("1.2", " — Blocked by: Phase 1.1", "b.go"),
		"later":   task("1.1", " — Blocked by: 2.1", "a.go") + task("2.1", "", "b.go"),
	} {
		if _, err := ParseWaves(wavesFile(t, raw)); err == nil || !strings.Contains(err.Error(), "Blocked by") {
			t.Fatalf("%s: want Blocked by refusal, got %v", name, err)
		}
	}
}

func TestWavesMetadataAndManifest(t *testing.T) {
	checkPlanMetadata(t)
	checkManifest(t)
}

func checkPlanMetadata(t *testing.T) {
	t.Helper()
	raw := "## Phases\n- **1.1 Work.** Make the feature.\n  Keep the detail.\n\n## Tasks\n" +
		"- [ ] Phase 1.1 — leaf: codex, Agent: codex — verify: go test ./internal/plans — findings: findings.json#one — owns: internal/a.go\n" +
		"- [ ] Phase 1.V — leaf: claude, Agent: claude\n"
	p, err := ParseWaves(wavesFile(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	task := p.Waves[0].Tasks[0]
	if task.Findings != "findings.json#one" || task.Verify != "go test ./internal/plans" || !strings.Contains(task.Task, "Keep the detail.") {
		t.Fatalf("metadata lost: %+v", task)
	}
	if !p.Waves[0].Tasks[1].Manual {
		t.Fatal("V with launch agent must remain manual")
	}
	for _, tail := range []string{".", ";", ",", ":"} {
		q, err := ParseWaves(wavesFile(t, "- [ ] 1.1 Do x — leaf: claude"+tail+" Agent: claude"+tail+" owns: a.go\n"))
		if err != nil || q.Waves[0].Tasks[0].Agent != "claude" || q.Waves[0].Tasks[0].Leaf != "claude" {
			t.Fatalf("tail %q: %v %+v", tail, err, q)
		}
	}
}

func checkManifest(t *testing.T) {
	t.Helper()
	manifest := `{"id":"1.1","wave":1,"agent":"codex","profile":"qa","owns":["internal/a.go"],"task":"Do work","verify":"test -f internal/a.go"}` + "\n" +
		`{"id":"1.V","wave":1,"agent":"in-context"}` + "\n" + `{"wave":1,"gate":"go vet ./internal/plans"}`
	got, err := ParseManifest(wavesFile(t, manifest))
	if err != nil {
		t.Fatal(err)
	}
	if got.Waves[0].Tasks[0].Profile != "qa" || !got.Waves[0].Tasks[1].Manual || got.Waves[0].Gate != "go vet ./internal/plans" {
		t.Fatalf("manifest: %+v", got)
	}
	_, err = ParseManifest(wavesFile(t, strings.Replace(manifest, "codex", "bogus", 1)))
	if err == nil || !strings.Contains(err.Error(), "Phase 1.1") {
		t.Fatalf("manifest refusal: %v", err)
	}
}

func TestWavesGateRefused(t *testing.T) {
	for _, verb := range []string{"add", "commit", "stash", "reset", "checkout", "restore", "clean", "push", "rebase", "merge"} {
		if GateRefused("go vet ./internal/plans && git "+verb+" x") == nil {
			t.Errorf("allowed %s", verb)
		}
	}
	if err := GateRefused("git diff --check && go vet ./internal/plans"); err != nil {
		t.Fatal(err)
	}
}

func TestWavesGateRefusedForms(t *testing.T) {
	for _, cmd := range []string{"git -C . commit -m x", "git -c a=b commit", "git --no-pager stash", "git --git-dir x rm f",
		"git --git-dir=.git tag v1", `git -C "my dir" push`, "git cherry-pick abc", "git rm a.go", "git am p.patch",
		"git apply --index p.diff", "git tag v1", "git switch main", "go vet ./... && git -C /r -c k=v reset --hard"} {
		if GateRefused(cmd) == nil {
			t.Errorf("%q must be refused", cmd)
		}
	}
	for _, cmd := range []string{"git -C . diff --stat", "git apply --check p.diff", "git log --grep commit", "git diff -- rm.go",
		"git status --short", "go test ./internal/plans"} {
		if err := GateRefused(cmd); err != nil {
			t.Errorf("%q refused: %v", cmd, err)
		}
	}
}

func TestWavesTaskVerifyAndOwnsRefused(t *testing.T) {
	task := func(attrs, owns string) string {
		return "- [ ] Phase 1.1 — leaf: codex, Agent: codex" + attrs + " — owns: " + owns + "\n"
	}
	cases := []struct{ name, raw, want string }{
		{"verify git -C", task(" — verify: git -C . commit -m x", "internal/a.go"), "verify:"},
		{"verify git rm", task(" — verify: go vet ./... && git rm a.go", "internal/a.go"), "verify:"},
		{"star", task("", "*"), `owns: "*"`},
		{"dot slash", task("", "./"), "repo root"},
		{"parent", task("", "../x"), "leaves the repo"},
		{"dotdot out", task("", "a/../../x"), "leaves the repo"},
		{"absolute", task("", "/etc/passwd"), "absolute"},
		{"collapses to root", task("", "a/.."), "repo root"},
		{"double star", task("", "**"), "everything"},
		{"bad glob", task("", "internal/[a"), "bad glob"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseWaves(wavesFile(t, c.raw))
			var refusal *WaveError
			if !errors.As(err, &refusal) || refusal.ID != "Phase 1.1" || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want Phase 1.1 refusal containing %q, got %v", c.want, err)
			}
		})
	}
	manifest := `{"id":"1.1","wave":1,"agent":"codex","owns":["internal/a.go",""],"task":"x"}`
	if _, err := ParseManifest(wavesFile(t, manifest)); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Errorf("empty owns entry: %v", err)
	}
	for _, ok := range []string{"internal/plans", "internal/plans/", "internal/*.go", "./internal/a.go"} {
		if _, err := ParseWaves(wavesFile(t, task(" — verify: git diff --check", ok))); err != nil {
			t.Errorf("owns %q refused: %v", ok, err)
		}
	}
}

func BenchmarkParseWaves(b *testing.B) {
	raw := "# Plan: bench\n\n## Tasks\n\n" + strings.Repeat("### Phase 1: wave\n\n- [ ] 1.1 task (agent: claude; profile: edit; owns: a.go)\n", 1)
	path := b.TempDir() + "/p.md"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = ParseWaves(path)
	}
}

func TestAddTaskOrderedOverlap(t *testing.T) {
	first := "- [ ] Phase 1.1 — First — leaf: claude, Agent: claude — owns: a.go\n"
	// wrap lands "Blocked by:" on its own indented line, then splits the key itself across a newline
	wrapped := "- [ ] Phase 1.2 — " + strings.Repeat("second ", 20) + "— leaf: claude, Agent: pi —\n" +
		"      Blocked\n" +
		"      by: Phase 1.1 — owns: a.go\n"
	file := wavesFile(t, "## Tasks\n\n"+first+wrapped)
	if _, err := ParseWaves(file); err != nil {
		t.Fatalf("ordered overlap across a wrapped blocker: %v", err)
	}
	_, err := AddTask(file, WaveTask{ID: "Phase 1.3", Task: "Third", Leaf: "claude", Agent: "pi", Owns: []string{"b.go"}})
	if err != nil {
		t.Fatalf("ordered overlap blocked an unrelated add: %v", err)
	}
	plain := "- [ ] Phase 1.2 — " + strings.Repeat("second ", 20) + "— leaf: claude, Agent: pi —\n" +
		"      Blocked by: Phase 1.1 — owns: a.go\n"
	if _, err := ParseWaves(wavesFile(t, "## Tasks\n\n"+first+plain)); err != nil {
		t.Fatalf("ordered overlap across an indented blocker line: %v", err)
	}
	bare := wavesFile(t, "## Tasks\n\n"+first)
	_, err = AddTask(bare, WaveTask{ID: "Phase 1.2", Task: "shares with no order", Leaf: "claude", Agent: "pi", Owns: []string{"a.go"}})
	if err == nil || !strings.Contains(err.Error(), "owns: overlaps Phase 1.1 at a.go") {
		t.Fatalf("unordered share: %v", err)
	}
	line := func(id, extra string) string {
		return "- [ ] Phase 1." + id + " — T — leaf: claude, Agent: pi" + extra + " — owns: a.go\n"
	}
	// 1.1 and 1.3 order against 1.2 but not each other: 1.2 must not hide 1.1 from 1.3
	hidden := "## Tasks\n\n" + line("1", "") + line("2", ", Blocked by: 1.1, 1.3") + line("3", "")
	if _, err := ParseWaves(wavesFile(t, hidden)); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("unordered pair behind a shared blocker: %v", err)
	}
	// a ticked intermediate is satisfied, so it orders nothing behind it
	done := "## Tasks\n\n" + line("1", ", Blocked by: 1.2") + strings.Replace(line("2", ", Blocked by: 1.3"), "[ ]", "[x]", 1) + line("3", "")
	if _, err := ParseWaves(wavesFile(t, done)); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("order through a ticked task: %v", err)
	}
}

func TestAddTaskRendersParsableLine(t *testing.T) {
	file := wavesFile(t, "## Tasks\n\n- [ ] Phase 1.1 — First — leaf: claude, Agent: claude — owns: a.go\n")
	_, err := AddTask(file, WaveTask{ID: "Phase 1.2", Task: "Second", Leaf: "claude", Agent: "pi", BlockedBy: []string{"Phase 1.1"}, Owns: []string{"b.go", "c.go"}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(file)
	if err != nil || len(p.Tasks) != 2 || !slices.Equal(p.Tasks[1].Owns, []string{"b.go", "c.go"}) {
		t.Fatalf("parsed %+v, err %v", p.Tasks, err)
	}
	for _, bad := range []WaveTask{
		{ID: "Phase 1.2", Task: "again", Leaf: "claude", Agent: "pi", Owns: []string{"d.go"}},
		{ID: "Phase 1.2 extra", Task: "odd id", Leaf: "claude", Agent: "pi", Owns: []string{"d.go"}},
		{ID: "Phase 1.3", Task: "no leaf", Agent: "pi", Owns: []string{"d.go"}},
	} {
		if _, err := AddTask(file, bad); err == nil {
			t.Fatalf("%+v accepted", bad)
		}
	}
}

// A line emitted by AddTask must survive both checklist and wave parsing after wrapping.
func TestTaskLineWraps(t *testing.T) {
	file := wavesFile(t, "## Tasks\n\n")
	task := WaveTask{ID: "Phase 2.6", Task: strings.Repeat("implement wrapped plan tasks ", 6) + "and check the result",
		Leaf: "claude", Agent: "pi", Owns: []string{"internal/plans/waves.go", "internal/plans/tick.go"}}
	if _, err := AddTask(file, task); err != nil {
		t.Fatal(err)
	}
	b := readFile(t, file)
	assertTaskWidth(t, b)
	if !strings.Contains(b, "\n      ") {
		t.Fatalf("task was not wrapped:\n%s", b)
	}
	assertWaveTaskReadsBack(t, file, task)
}

func assertWaveTaskReadsBack(t *testing.T, file string, task WaveTask) {
	t.Helper()
	p, err := ParseWaves(file)
	if err != nil || len(p.Waves) != 1 || len(p.Waves[0].Tasks) != 1 {
		t.Fatalf("wave parse = %+v, %v", p, err)
	}
	got := p.Waves[0].Tasks[0]
	if got.ID != task.ID || got.Agent != task.Agent || got.Leaf != task.Leaf || !slices.Equal(got.Owns, task.Owns) {
		t.Fatalf("wave task changed on read: %+v", got)
	}
	assertChecklistTaskReadsBack(t, file, task)
}

func assertChecklistTaskReadsBack(t *testing.T, file string, task WaveTask) {
	t.Helper()
	checklist, err := Parse(file)
	if err != nil || len(checklist.Tasks) != 1 || !strings.Contains(checklist.Tasks[0].Title, task.Task) ||
		!slices.Equal(checklist.Tasks[0].Owns, task.Owns) {
		t.Fatalf("checklist task changed on read: %+v, %v", checklist, err)
	}
}

func TestTaskLineWrapsListMarker(t *testing.T) {
	file := wavesFile(t, "## Tasks\n\n")
	task := WaveTask{ID: "Phase 2.7", Task: strings.Repeat("a", 105) + " 1. do", Leaf: "claude", Agent: "pi", Owns: []string{"internal/plans/waves.go"}}
	if _, err := AddTask(file, task); err != nil {
		t.Fatal(err)
	}
	p, err := Parse(file)
	if err != nil || len(p.Tasks) != 1 || !strings.Contains(p.Tasks[0].Title, task.Task) || !slices.Equal(p.Tasks[0].Owns, task.Owns) {
		t.Fatalf("wrapped marker detached the task: %+v, %v", p, err)
	}
}

func TestVerifyShape(t *testing.T) {
	for cmd, allowed := range map[string]bool{
		"go test ./pkg":                            true,
		"rtk go test ./x -run T":                   true,
		"GOOS=linux go build ./...":                true,
		"claude-code agents diff --check --path a": true,
		"claude-code agents lint internal/a.go":    true,
		"claude-code agents lint --format json a":  true,
		"claude-code agents lint ../outside.go":    false,
		"claude-code doctor":                       true,
		"make test":                                false,
		"go test ./... | tee x":                    false,
		"go test -o /tmp/x ./pkg":                  false,
		"curl x":                                   false,
		"go test ./internal/x -run 'A|B$'":         true,
		"go vet ./a && GOOS=windows go vet ./b":    true,
		"claude-code doctor prompts":               true,
		"go test ./$(id)":                          false,
		"go test -run $(id) ./x":                   false,
		"claude-code doctor $(id)":                 false,
		"claude-code agents diff --check > /tmp/x": false,
		"go test ./x `id`":                         false,
		"go test ./../other":                       false,
		"GOOS=$(id) go test ./x":                   false,
		"claude-code doctor secrets --fix":         false,
		"claude-code agents diff --check --base x": false,
		"go test ./x; id":                          false,
		"go test ./x\nid":                          false,
	} {
		if err := VerifyShape(cmd); (err == nil) != allowed {
			t.Errorf("VerifyShape(%q) = %v, allowed %v", cmd, err, allowed)
		}
	}
}
