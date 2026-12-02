package plans

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/dev/mdlint"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func userTickPlan(t *testing.T, body string) string {
	t.Helper()
	hermetic(t)
	p := filepath.Join(t.TempDir(), "plan.md")
	writeFile(t, p, body)
	return p
}

// TestTickRangeSkipsDraftMirror is the regression test: a range tick never lands on an unapproved draft's mirror.
func TestTickRangeSkipsDraftMirror(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	clockAt(t, "2026-01-03")
	repo := t.TempDir()
	hosttest.In(t, repo, "init", "-q", "-b", "main")
	hosttest.In(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	base := strings.TrimSpace(hosttest.In(t, repo, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hosttest.In(t, repo, "add", "a.go")
	hosttest.In(t, repo, "commit", "-q", "-m", "a\n\nTask: 2026-01-03-approved 1.1")

	home := Home(repo)
	approved, draft := filepath.Join(home, "2026-01-03-approved.md"), filepath.Join(home, "2026-01-02-draft.md")
	for _, p := range []string{approved, draft} {
		writeFile(t, p, "- [ ] 1.1 Task owns: a.go\n")
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(approved, old, old); err != nil { // the draft is newer, so only the skip keeps it out
		t.Fatal(err)
	}
	drafts := []string{draft}

	if err := TickRange(context.Background(), repo, "", base+"..HEAD", "", drafts, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(approved); !strings.Contains(string(b), "- [x] 1.1") {
		t.Errorf("approved plan not ticked:\n%s", b)
	}
	if b, _ := os.ReadFile(draft); strings.Contains(string(b), "[x]") {
		t.Errorf("draft mirror ticked:\n%s", b)
	}
	if err := TickRange(context.Background(), repo, "", base+"..HEAD", draft, drafts, true, io.Discard); err == nil {
		t.Error("--plan naming a draft mirror must be refused")
	}
}

// landRepo commits each file on its own and returns the repo with one Commit (7-char sha, files) per file.
func landRepo(t *testing.T, files ...string) (string, []Commit) {
	t.Helper()
	repo := t.TempDir()
	hosttest.In(t, repo, "init", "-q", "-b", "main")
	var out []Commit
	for _, f := range files {
		writeFile(t, filepath.Join(repo, f), "x")
		hosttest.In(t, repo, "add", f)
		hosttest.In(t, repo, "commit", "-q", "-m", f)
		out = append(out, Commit{Sha: strings.TrimSpace(hosttest.In(t, repo, "rev-parse", "--short=7", "HEAD")), Files: []string{f}})
	}
	return repo, out
}

// A named commit that touches only some owned files still ticks, and its note names the untouched ones.
func TestNamedSubsetCommitTicksAndNotes(t *testing.T) {
	hermetic(t)
	repo, cs := landRepo(t, "a.go")
	plan := filepath.Join(t.TempDir(), "2026-10-05-p.md")
	writeFile(t, plan, "- [ ] 1.1 Pair owns: a.go, b.go\n- [ ] 1.2 Bare\n")
	c := Commit{Sha: cs[0].Sha, Files: cs[0].Files, Message: "feat: a\r\n\r\nTask: 2026-10-05-p 1.1\r\nTask: 2026-10-05-p 1.2\r\n"}
	res, err := tickCommits(repo, plan, []Commit{c}, false, nil)
	if err != nil || len(res) != 1 || len(res[0].Ticked) != 2 || len(res[0].Notes) != 1 || !strings.Contains(res[0].Notes[0], "owns: b.go") {
		t.Fatalf("results %+v err=%v", res, err)
	}
	if got := readFile(t, plan); !strings.Contains(got, "[x] 1.1") || !strings.Contains(got, "[x] 1.2 Bare ("+cs[0].Sha+")") {
		t.Fatalf("a named task with missing or no owns must tick:\n%s", got)
	}
}

// A shorthand or misplaced owns: entry counts a committed file under a row entry's dir; a real miss still warns.
func TestMissingOwnsResolvesShorthand(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name        string
		owns, files []string
		want        string
	}{
		{"3.10 sibling subdir", []string{"internal/agent/ancestry.go", "ask/ask.go"},
			[]string{"internal/agent/ancestry.go", "internal/agent/ancestry_test.go", "internal/agent/ask/ask.go"}, ""},
		{"3.27 misplaced dir", []string{"internal/hooks/wthook/claims.go", "internal/hooks/handback_verify.go", "internal/hooks/worktree.go"},
			[]string{"internal/hooks/handback_verify.go", "internal/hooks/wthook/claims.go", "internal/hooks/wthook/worktree.go"}, ""},
		{"3.21 true miss", []string{"internal/hooks/safety/policy.go", "stamp.go"},
			[]string{"internal/hooks/safety/policy.go", "internal/hooks/safety/policy_test.go"}, "internal/hooks/safety/stamp.go"},
	} {
		if got := strings.Join(missingOwns(root, tc.owns, tc.files), ", "); got != tc.want {
			t.Errorf("%s: missing %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A trailer commit ticks only its named task even when it covers every file of two others.
func TestTrailerCommitIgnoresCoverage(t *testing.T) {
	hermetic(t)
	repo, cs := landRepo(t, "a.go")
	plan := filepath.Join(t.TempDir(), "2026-10-05-p.md")
	writeFile(t, plan, "- [ ] 1.1 One owns: a.go\n- [ ] 1.2 Two owns: a.go\n- [ ] 1.3 Three owns: a.go\n")
	c := Commit{Sha: cs[0].Sha, Files: cs[0].Files, Message: "feat: a\n\nTask: 2026-10-05-p 1.1\n"}
	if _, err := tickCommits(repo, plan, []Commit{c}, false, nil); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, plan); strings.Count(got, "[x]") != 1 || !strings.Contains(got, "[x] 1.1") {
		t.Fatalf("only 1.1 may tick:\n%s", got)
	}
}

// A task with no owns: ticks, reopens and strikes by hand; a two-line task keeps every line within 120 columns.
func TestPlanTaskOps(t *testing.T) {
	hermetic(t)
	plan := filepath.Join(t.TempDir(), "plan.md")
	long := strings.Repeat("word ", 20) + "tail"
	writeFile(t, plan, "- [ ] 1.1 Manual step <!-- working: x -->\n- [ ] 1.2 Two lines "+long+"\n  second line "+long+"\n- [ ] 1.3 Next\n")
	if _, err := MarkDone(plan, "1.1", "abc1234"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, plan); !strings.HasPrefix(got, "- [x] 1.1 Manual step (abc1234)\n") {
		t.Fatalf("done:\n%s", got)
	}
	if err := Reopen("", plan, "1.1"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, plan); !strings.HasPrefix(got, "- [ ] 1.1 Manual step\n") {
		t.Fatalf("reopen must drop the tick and the sha:\n%s", got)
	}
	if err := Strike(plan, "1.2", "folded into 1.1"); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, plan)
	for l := range strings.SplitSeq(got, "\n") {
		if utf8.RuneCountInString(l) > 120 {
			t.Fatalf("line over 120 columns: %q", l)
		}
	}
	p := parseBytes(plan, []byte(got))
	if len(p.Tasks) != 3 || !p.Tasks[1].Dropped || p.Tasks[1].ID != "1.2" || p.Tasks[2].Dropped || !strings.HasSuffix(strings.TrimSpace(got[:strings.Index(got, "- [ ] 1.3")]), "CANCELED: folded into 1.1") {
		t.Fatalf("strike shape:\n%s", got)
	}
	if s := summarize(p); s.Total != 2 || s.Dropped != 1 {
		t.Fatalf("summary %+v", s)
	}
	if err := Strike(plan, "1.3", "why"); err != nil {
		t.Fatal(err)
	}
	if err := Reopen("", plan, "1.3"); err != nil || readFile(t, plan) != got {
		t.Fatalf("reopen must undo a one-line strike byte for byte (err=%v):\n%s", err, readFile(t, plan))
	}
	if Strike(plan, "1.1", "") == nil {
		t.Fatal("a strike needs a reason")
	}
	if _, err := MarkDone(plan, "1.3", ""); err != nil || Strike(plan, "1.3", "x") == nil {
		t.Fatalf("a ticked task must refuse a strike (done err=%v)", err)
	}
}

func assertTaskWidth(t *testing.T, text string) {
	t.Helper()
	for line := range strings.SplitSeq(text, "\n") {
		if utf8.RuneCountInString(line) > mdlint.Width {
			t.Errorf("line exceeds width: %q", line)
		}
	}
}

func assertTickText(t *testing.T, plan string, before Plan, out, sha string) {
	t.Helper()
	if strings.Count(out, "("+sha+")") != len(before.Tasks) {
		t.Fatalf("missing sha on ticked tasks:\n%s", out)
	}
	assertTaskWidth(t, out)
	after := parseBytes(plan, []byte(out))
	if len(after.Tasks) != len(before.Tasks) {
		t.Fatalf("task count changed: %+v", after.Tasks)
	}
	for i, task := range after.Tasks {
		if !task.Done || task.Sha != sha || task.Title != before.Tasks[i].Title {
			t.Errorf("task %d did not survive tick: before %+v, after %+v", i, before.Tasks[i], task)
		}
	}
}

func TestAuditAcceptsWrappedTick(t *testing.T) {
	hermetic(t)
	repo, commits := landRepo(t, "a.go")
	plan := filepath.Join(t.TempDir(), "plan.md")
	original := "- [ ] 1.1 " + strings.Repeat("word ", 19) + "owns: a.go\n"
	writeFile(t, plan, original)
	if _, err := MarkDone(plan, "1.1", commits[0].Sha); err != nil {
		t.Fatal(err)
	}
	edits, same := fileEdits(plan, []byte(original), []byte(readFile(t, plan)))
	if !same || len(edits) != 1 || edits[0].after.End == edits[0].before.End {
		t.Fatalf("expected a wrapped task edit: %+v, same=%v", edits, same)
	}
	v := verifier{ctx: context.Background(), root: repo, trunk: "main"}
	if why := v.tick(edits[0]); why != "" {
		t.Fatalf("valid wrapped tick refused: %s", why)
	}
}

func TestTickWrappedListMarker(t *testing.T) {
	hermetic(t)
	plan := filepath.Join(t.TempDir(), "plan.md")
	text := "- [ ] 1.1 Task\n  " + strings.Repeat("a", 105) + " 1. do\n"
	writeFile(t, plan, text)
	before := parseBytes(plan, []byte(text)).Tasks[0]
	if _, err := MarkDone(plan, "1.1", "abcdef123456"); err != nil {
		t.Fatal(err)
	}
	written := readFile(t, plan)
	got := parseBytes(plan, []byte(written)).Tasks
	if len(got) != 1 || got[0].Title != before.Title || got[0].Sha != "abcdef123456" || !got[0].Done {
		t.Fatalf("wrapped marker detached the sha or task: %+v\n%s", got, written)
	}
	assertTaskWidth(t, written)
}

func TestReopenNearWidthContinuation(t *testing.T) {
	hermetic(t)
	plan := filepath.Join(t.TempDir(), "plan.md")
	original := "- [ ] 1.1 Case\n  " + strings.Repeat("word ", 22) + "end\n"
	writeFile(t, plan, original)
	if _, err := MarkDone(plan, "1.1", "abcdef123456"); err != nil {
		t.Fatal(err)
	}
	written := readFile(t, plan)
	assertTaskWidth(t, written)
	if got := parseBytes(plan, []byte(written)).Tasks; len(got) != 1 || got[0].Sha != "abcdef123456" || got[0].End == got[0].Start+1 {
		t.Fatalf("expected a sha continuation: %+v\n%s", got, written)
	}
	if err := Reopen("", plan, "1.1"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, plan); got != original {
		t.Fatalf("reopen moved continuation words:\n%s", got)
	}
}

func TestTickWrapsSha(t *testing.T) {
	hermetic(t)
	plan := filepath.Join(t.TempDir(), "plan.md")
	// Both tasks end near the limit; the first already has a continuation line.
	first := strings.Join(mdlint.WrapItem("- [ ] 1.1 "+strings.Repeat("long task words ", 13)+"last"), "\n")
	second := "- [ ] 1.2 " + strings.Repeat("word ", 21) + "end"
	original := first + "\n" + second + "\n"
	writeFile(t, plan, original)
	before := parseBytes(plan, []byte(original))
	sha := "abcdef123456"
	message := "feat: tasks\n\nTask: plan 1.1\nTask: plan 1.2\n"
	out, ticked, _, ids := tickText("", plan, original, Commit{Sha: sha, Message: message}, true, "", nil)
	if len(ticked) != 2 || !slices.Equal(ids, []string{"1.1", "1.2"}) {
		t.Fatalf("ticked %v, ids %v", ticked, ids)
	}
	assertTickText(t, plan, before, out, sha)
	// Exercise the real writer and reverse a SHA-only continuation on the second task.
	if _, err := MarkDone(plan, "1.2", sha); err != nil {
		t.Fatal(err)
	}
	written := readFile(t, plan)
	writtenTasks := parseBytes(plan, []byte(written)).Tasks
	if len(writtenTasks) != 2 || writtenTasks[1].Sha != sha || writtenTasks[1].End == writtenTasks[1].Start {
		t.Fatalf("written task lost its wrapped sha: %+v\n%s", writtenTasks, written)
	}
	if err := Reopen("", plan, "1.2"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, plan); got != original {
		t.Fatalf("reopen changed task lines:\n%s", got)
	}
}

// TaskPlans lists every candidate so the CLI can refuse a non-unique id.
func TestTaskPlansListsEveryHolder(t *testing.T) {
	hermetic(t)
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "2026-10-01-a.md"), "- [ ] 1.1 One\n")
	writeFile(t, filepath.Join(home, "2026-10-02-b.md"), "- [ ] 1.1 Other\n- [x] 1.2 Done\n")
	open := func(t Task) bool { return !t.Done && !t.Dropped }
	if got := TaskPlans(home, nil, "1.1", open); len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	if got := TaskPlans(home, nil, "1.2", open); len(got) != 0 {
		t.Fatalf("a ticked task is not open: %v", got)
	}
}

// Only a plan dated within the window (boundary day included) or a task claimed here is ticked by a commit.
func TestEligibilityWindowAndClaim(t *testing.T) {
	hermetic(t)
	clockAt(t, "2026-11-10")
	repo, cs := landRepo(t, "a.go")
	home := Home(repo)
	names := map[string]string{"old": "2026-11-02-old.md", "edge": "2026-11-03-edge.md", "new": "2026-11-08-new.md"}
	for _, n := range names {
		writeFile(t, filepath.Join(home, n), "- [ ] 1.1 Task owns: a.go, zzz.go\n")
	}
	res, _, err := TickCommit(repo, cs[0].Sha, cs[0].Files, nil)
	if err != nil || len(res) != 2 {
		t.Fatalf("eligible candidates: %+v, %v", res, err)
	}
	for _, n := range names {
		if strings.Contains(readFile(t, filepath.Join(home, n)), "partly landed") {
			t.Fatal("unnamed task annotated")
		}
	}
	claimed := filepath.Join(home, names["old"])
	writeFile(t, claimed, "- [ ] 1.1 Task owns: a.go, zzz.go <!-- working: x · worktree main -->\n")
	res, _, err = TickCommit(repo, cs[0].Sha, cs[0].Files, nil)
	if err != nil || len(res) != 1 || res[0].Plan != claimed {
		t.Fatalf("only the newly claimed plan is a new candidate: %+v, %v", res, err)
	}
}

// A trailer names its plan, so a task in an old plan ticks without --plan; unnamed coverage there stays silent.
func TestTickRangeNamedTaskIgnoresPlanAge(t *testing.T) {
	hermetic(t)
	clockAt(t, "2026-11-10")
	repo, base := tickRangeRepo(t)
	old := filepath.Join(Home(repo), "2026-01-01-old.md")
	unnamed := filepath.Join(Home(repo), "2026-01-02-unnamed.md")
	writeFile(t, old, "- [ ] 1.1 Task owns: internal/a/a.go\n")
	writeFile(t, unnamed, "- [ ] 1.1 Task owns: internal/a/a.go\n")
	var out strings.Builder
	if err := TickRange(context.Background(), repo, "", base+"..HEAD", "", nil, false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, old), "[x] 1.1") || strings.Contains(readFile(t, unnamed), "[x]") || strings.Contains(out.String(), "unnamed") {
		t.Fatalf("named old plan must tick and the unnamed old plan stay silent: %s", out.String())
	}
}

// gitRepo is a repo on branch br with one seed commit.
func gitRepo(t *testing.T, br string) string {
	t.Helper()
	if br == "main" {
		return hosttest.Repo(t) // a copy of one shared template: no git init or commit per test
	}
	repo := t.TempDir()
	hosttest.In(t, repo, "init", "-q", "-b", br)
	hosttest.In(t, repo, "commit", "-q", "--allow-empty", "-m", "seed")
	return repo
}

// Trunk is origin/HEAD, else init.defaultBranch, main or master, whichever exists; with none, nothing is trunk.
func TestTrunkTipFailsClosedWithoutTrunk(t *testing.T) {
	hermetic(t)
	ctx := context.Background()
	repo := gitRepo(t, "trunk")
	if _, on, err := trunkTip(ctx, repo); !errors.Is(err, ErrNoTrunk) || on {
		t.Fatalf("a repo with no main, master or default must not guess its checked-out branch: on=%v err=%v", on, err)
	}
	hosttest.In(t, repo, "branch", "main")
	if _, on, err := trunkTip(ctx, repo); err != nil || on {
		t.Fatalf("trunk beside an existing main is not the landing branch: on=%v err=%v", on, err)
	}
	hosttest.In(t, repo, "update-ref", "refs/remotes/origin/old", "HEAD")
	hosttest.In(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/old")
	hosttest.In(t, repo, "checkout", "-q", "main")
	if _, on, err := trunkTip(ctx, repo); err != nil || !on {
		t.Fatalf("origin/HEAD naming a branch with no local copy must fall through to main: on=%v err=%v", on, err)
	}
	hosttest.In(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/gone")
	hosttest.In(t, repo, "checkout", "-q", "main")
	if tip, on, err := trunkTip(ctx, repo); err != nil || !on || tip == "" {
		t.Fatalf("a stale origin/HEAD must fall through to main: tip=%q on=%v err=%v", tip, on, err)
	}
	lane := filepath.Join(t.TempDir(), "lane")
	hosttest.In(t, repo, "worktree", "add", "-q", "-b", "lane", lane)
	if _, on, _ := trunkTip(ctx, lane); on {
		t.Fatal("a linked worktree never lands")
	}
	hosttest.In(t, repo, "checkout", "-q", "--detach")
	if _, on, _ := trunkTip(ctx, repo); on {
		t.Fatal("a detached HEAD lands nothing")
	}
}

// A lane commit only marks its task; cherry-picked, rebased or squashed onto trunk, its trailer ticks it once.
func TestNamedTaskTicksWhenItsCommitLands(t *testing.T) {
	hermetic(t)
	repo := gitRepo(t, "main")
	plan := filepath.Join(Home(repo), "2026-10-05-p.md")
	writeFile(t, plan, "- [ ] 1.1 One owns: a.go\n- [ ] 1.2 Two owns: b.go\n- [ ] 1.3 Three owns: c.go\n")
	lane := filepath.Join(t.TempDir(), "lane")
	hosttest.In(t, repo, "worktree", "add", "-q", "-b", "lane", lane)
	for i, f := range []string{"a.go", "b.go", "c.go"} {
		writeFile(t, filepath.Join(lane, f), "x")
		hosttest.In(t, lane, "add", f)
		hosttest.In(t, lane, "commit", "-q", "-m", "feat: "+f+"\n\nTask: 2026-10-05-p 1."+string(rune('1'+i)))
	}
	laneHead := strings.TrimSpace(hosttest.In(t, lane, "rev-parse", "HEAD"))
	res, _, err := TickCommit(lane, laneHead, nil, nil)
	noErr(t, err)
	if len(res) != 1 || res[0].Lane != "lane" {
		t.Fatalf("a lane commit marks its task in the lane: %+v", res)
	}
	wantText(t, "a lane commit ticks nothing", readFile(t, plan), []string{"1.3 Three owns: c.go — in lane lane (" + laneHead[:7] + ")"}, []string{"[x]"})
	hosttest.In(t, repo, "cherry-pick", "lane~2")
	hosttest.In(t, repo, "merge", "--squash", "lane~1")
	hosttest.In(t, repo, "commit", "-q", "-m", "feat: squash\n\nTask: 2026-10-05-p 1.2")
	for sha := range strings.FieldsSeq(hosttest.In(t, repo, "rev-list", "--reverse", "-2", "HEAD")) {
		_, _, err := TickCommit(repo, sha, nil, nil)
		noErr(t, err)
	}
	wantText(t, "cherry-pick and squash keep their trailers, the unlanded task stays open", readFile(t, plan), []string{"[x] 1.1", "[x] 1.2"}, []string{"[x] 1.3"})
	var out strings.Builder
	if err := TickRange(context.Background(), lane, "lane", "main~1..HEAD", "", nil, false, &out); !errors.Is(err, ErrNotOnTrunk) {
		t.Fatalf("a range tick from a lane must say why nothing ticked: %v", err)
	}
}

// A reopened task stays open through a tick of its old commit; a new trailer commit ticks it again.
func TestReopenedTaskTicksOnlyOnNewCommit(t *testing.T) {
	hermetic(t)
	repo := gitRepo(t, "main")
	plan := filepath.Join(Home(repo), "2026-10-05-p.md")
	writeFile(t, plan, "- [ ] 1.1 One owns: a.go\n")
	commit := func(f string) string {
		writeFile(t, filepath.Join(repo, f), "x")
		hosttest.In(t, repo, "add", f)
		hosttest.In(t, repo, "commit", "-q", "-m", "feat: "+f+"\n\nTask: 2026-10-05-p 1.1")
		return strings.TrimSpace(hosttest.In(t, repo, "rev-parse", "HEAD"))
	}
	tick := func(sha string) string {
		if _, _, err := TickCommit(repo, sha, nil, nil); err != nil {
			t.Fatal(err)
		}
		return readFile(t, plan)
	}
	old := commit("a.go")
	if got := tick(old); !strings.Contains(got, "[x] 1.1") {
		t.Fatalf("the trailer commit must tick:\n%s", got)
	}
	if err := Reopen(repo, plan, "1.1"); err != nil {
		t.Fatal(err)
	}
	if got := tick(old); !strings.Contains(got, "[ ] 1.1") || !strings.Contains(got, "reopened") {
		t.Fatalf("a commit before the reopen must not re-tick:\n%s", got)
	}
	if got := tick(commit("b.go")); !strings.Contains(got, "[x] 1.1") {
		t.Fatalf("a new trailer commit must tick the reopened task:\n%s", got)
	}
}

// An id resolves to one open task; a closed or unknown id is a note naming what is near; an ambiguous one refuses.
func TestTaskTrailersRefusals(t *testing.T) {
	hermetic(t)
	repo := gitRepo(t, "main")
	home := Home(repo)
	writeFile(t, filepath.Join(home, "2026-10-05-a.md"), "- [ ] 1.1 One\n- [x] 1.2 Done\n- [ ] ~~1.3 Struck~~ — superseded: no\n- [ ] Phase 2.1 Spaced\n")
	writeFile(t, filepath.Join(home, "2026-10-04-b.md"), "- [ ] 1.1 Twin\n")
	writeFile(t, filepath.Join(home, "2026-01-01-old.md"), "- [ ] 9.1 Old\n")
	cases := []struct{ id, plan, want string }{
		{"1.1", "", "2026-10-04-b and 2026-10-05-a"},
		{"1.1", filepath.Join(home, "2026-10-04-b.md"), "\n\nTask: 2026-10-04-b 1.1"},
		{"1.2", "", "already ticked or struck in 2026-10-05-a"},
		{"1.2", "", "plan task '1.2' --reopen --plan '"},
		{"1.3", "", "already ticked or struck in 2026-10-05-a"},
		{"1.4", "", "nearest ids: 1.1"},
		{"Phase 2.1", "", "\n\nTask: 2026-10-05-a Phase 2.1"},
		{"9.1", "", "--plan <file> reaches any"},
		{"9.1", filepath.Join(home, "2026-01-01-old.md"), "\n\nTask: 2026-01-01-old 9.1"},
	}
	for _, c := range cases {
		got, notes, err := TaskTrailers(repo, c.plan, []string{c.id})
		if msg := got + strings.Join(notes, "\n") + fmt.Sprint(err); !strings.Contains(msg, c.want) {
			t.Errorf("%q --plan %q: got %q, %q, %v; want %q", c.id, c.plan, got, notes, err, c.want)
		}
		if strings.Contains(c.want, " and ") != (err != nil) {
			t.Errorf("%q --plan %q: only an id open in two plans refuses, got %v", c.id, c.plan, err)
		}
	}
}

func TestTaskTrailerGitDifferential(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cases := []struct {
		body   string
		strict bool
	}{
		{"Task: p 1\n continuation prose\n", false},
		{"Task:  p 1\n", false}, {"Task \t: p   1\n", false},
		{"Task: p\n 1\n", false}, {"Task: p 1\r\nSigned-off-by: A <a@b>\r\n", false},
		{"Signed-off-by: A <a@b>\nTask: p 1", false},
		{"Task: p 1\nTask: p 2\n", false},
		{"Task:\n p 1\n", false}, {"Foo:\nTask: p 1\n", false}, {"123: x\nTask: p 1\n", false},
		{"prose\nSigned-off-by: A <a@b>\nTask: p 1\n", true},
		{"> Task: p 1\nSigned-off-by: A <a@b>\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.body, func(t *testing.T) {
			t.Parallel() // each case spawns one git; the helpers share no state
			message := "subject\n\n" + tc.body
			values := gitTaskValues(t, git, message)
			if got := taskTrailerValues(message); !tc.strict && !slices.Equal(got, values) {
				t.Errorf("Go values=%q git=%q", got, values)
			}
			for i, value := range values {
				values[i] = strings.Join(strings.Fields(value), " ")
			}
			for _, id := range []string{"1", "2", "1 continuation prose"} {
				want := !tc.strict && slices.Contains(values, "p "+id)
				if got := namesTask(message, "p.md", id); got != want {
					t.Errorf("id=%q Go=%v git=%q strict=%v", id, got, values, tc.strict)
				}
			}
		})
	}
}

func gitTaskValues(t *testing.T, git, message string) []string {
	t.Helper()
	cmd := exec.Command(git, "-c", "trailer.separators=:", "interpret-trailers", "--parse")
	cmd.Stdin = strings.NewReader(message)
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(key), "Task") {
			values = append(values, strings.TrimSpace(value))
		}
	}
	return values
}

func TestStrikeWith(t *testing.T) {
	plan := filepath.Join(t.TempDir(), "2026-11-24-x.md")
	writeFile(t, plan, "- [ ] 1.1 Task\n")
	for _, c := range [][2]string{{"bogus", "note:a.md"}, {"obsolete", "junk"}, {"obsolete", "note:a.md x"}, {"obsolete", "note:a\u00a0b"}, {"obsolete", "commit:nothex"}} {
		if _, err := StrikeWith(plan, "1.1", c[0], c[1]); err == nil {
			t.Errorf("StrikeWith(%q, %q) = nil, want error", c[0], c[1])
		}
	}
	if _, err := StrikeWith(plan, "1.1", "obsolete", "note:a.md"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(plan)
	if !strings.Contains(string(b), "CANCELED: obsolete — evidence: note:a.md") {
		t.Errorf("plan = %q", b)
	}
}

func TestUnreadableMirrorRecordPreventsTick(t *testing.T) {
	for _, scope := range []string{"repo", paths.HomeRepo} {
		t.Run(scope, func(t *testing.T) {
			hermetic(t)
			repo, base := tickRangeRepo(t)
			home := Home(repo)
			if scope == paths.HomeRepo {
				home = Home("")
			}
			plan := filepath.Join(home, "2026-11-09-draft.md")
			body := "- [ ] 1.1 Draft owns: internal/a/a.go\n"
			writeFile(t, plan, body)
			if err := os.MkdirAll(DestRecordPath("draft"), 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := os.ReadFile(DestRecordPath("draft")); err == nil {
				t.Fatal("fixture record must be unreadable")
			}
			drafts := MirrorDests()
			if !slices.Contains(drafts, plan) {
				t.Fatalf("unreadable record left readable draft out of exclusions: %v", drafts)
			}
			if err := TickRange(context.Background(), repo, "", base+"..HEAD", "", drafts, false, io.Discard); err != nil {
				t.Fatal(err)
			}
			wantBytes(t, plan, "unapproved draft", body)
		})
	}
}

func TestClearClaimOwnedRejectsEmptyOwner(t *testing.T) {
	plan := userTickPlan(t, "- [ ] 1.1 Task owns: a.go <!-- working: alice -->\n")
	before := readFile(t, plan)
	if err := ClearClaimOwned(plan, "1.1", ""); err != nil {
		t.Fatal(err)
	}
	wantBytes(t, plan, "alice's claim with empty caller", before)
}

// An emptied record names no mirror; a truncated or otherwise unreadable one excludes every plan (fail closed).
func TestMirrorDestsTreatsTruncatedRecordAsAbsent(t *testing.T) {
	hermetic(t)
	live := filepath.Join(Home(t.TempDir()), "2026-11-09-live.md")
	approved := filepath.Join(filepath.Dir(live), "2026-11-09-approved.md") // filed from a draft whose record was retired
	other := filepath.Join(ScratchDir(), "other.dest")
	writeFile(t, live, "- [ ] 1.1 Live\n")
	writeFile(t, approved, "- [ ] 1.1 Approved\n")
	writeFile(t, other, "")
	if err := RecordDest("live", live); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{"emptied": "", "truncated": live[:len(live)-6], "relative": "plans/x.md", "two lines": live + "\nx.md"}
	for name, body := range bad {
		writeFile(t, other, body)
		if got, ok := ReadRecordedDest("other"); ok {
			t.Errorf("%s record %q read back as destination %q", name, body, got)
		}
		if got := MirrorDests(); slices.Contains(got, approved) != (name != "emptied") || !slices.Contains(got, live) {
			t.Errorf("%s record: MirrorDests = %v (only the emptied one leaves approved out)", name, got)
		}
	}
	if err := os.Remove(other); err != nil || os.MkdirAll(DestRecordPath("other"), 0o700) != nil {
		t.Fatal("cannot build an unreadable record")
	}
	if got := MirrorDests(); !slices.Contains(got, approved) || !slices.Contains(got, live) {
		t.Errorf("unreadable record must still fail closed to every plan: %v", got)
	}
}

// Only a real trailer names a task: quoted, indented, prose-adjacent and first-paragraph lines never do.
func TestTaskTrailerMustBeAGitTrailer(t *testing.T) {
	const line = "Task: 2026-11-18-p 1.1"
	cases := []struct {
		name, msg string
		want      bool
	}{
		{"trailer", "feat: a\n\n" + line, true},
		{"trailer with sign-off", "feat: a\n\nBody.\n\nSigned-off-by: A <a@b>\n" + line + "\n", true},
		{"crlf", "feat: a\r\n\r\n" + line + "\r\n", true},
		{"indented quote", "revert: q\n\nOriginal message:\n    " + line + "\n\nNot completed.", false},
		{"indented last paragraph", "revert: q\n\n    " + line, false},
		{"angle quote", "revert: q\n\n> " + line, false},
		{"prose after", "fix: p\n\n" + line + "\nThis was only an example.", false},
		{"not the last paragraph", "fix: p\n\n" + line + "\n\nMore body.", false},
		{"subject paragraph", "fix: p\n" + line, false},
		{"squash summary", "Squashed commit of the following:\n\ncommit abc\nAuthor: A <a@b>\n\n    feat: x\n\n    " + line + "\n", false},
	}
	for _, c := range cases {
		if got := namesTask(c.msg, "/p/2026-11-18-p.md", "1.1"); got != c.want {
			t.Errorf("%s: namesTask = %v, want %v", c.name, got, c.want)
		}
	}
}

// A merge commit's own trailer ticks when the range lands, which --no-merges used to hide.
func TestTickRangeCountsMergeCommitTrailer(t *testing.T) {
	hermetic(t)
	repo := gitRepo(t, "main")
	plan := filepath.Join(Home(repo), "2026-11-18-p.md")
	writeFile(t, plan, "- [ ] 1.1 One\n")
	hosttest.In(t, repo, "checkout", "-q", "-b", "side")
	hosttest.In(t, repo, "commit", "-q", "--allow-empty", "-m", "feat: side")
	hosttest.In(t, repo, "checkout", "-q", "main")
	hosttest.In(t, repo, "commit", "-q", "--allow-empty", "-m", "feat: main")
	hosttest.In(t, repo, "merge", "-q", "--no-ff", "side", "-m", "Merge side\n\nTask: 2026-11-18-p 1.1")
	if err := TickRange(context.Background(), repo, "", "HEAD^1..HEAD", "", nil, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, plan); !strings.Contains(got, "[x] 1.1") {
		t.Fatalf("the merge commit's trailer must tick:\n%s", got)
	}
}

// With no trunk to name, a named commit ticks nothing and says so; a repo with no plans stays silent.
func TestTickCommitWithoutTrunkTicksNothing(t *testing.T) {
	hermetic(t)
	repo := gitRepo(t, "trunk")
	if _, _, err := TickCommit(repo, "HEAD", nil, nil); err != nil {
		t.Fatalf("no plans, no complaint: %v", err)
	}
	plan := filepath.Join(Home(repo), "2026-11-18-p.md")
	writeFile(t, plan, "- [ ] 1.1 One\n")
	hosttest.In(t, repo, "commit", "-q", "--allow-empty", "-m", "feat: a\n\nTask: 2026-11-18-p 1.1")
	if _, _, err := TickCommit(repo, "HEAD", nil, nil); !errors.Is(err, ErrNoTrunk) {
		t.Fatalf("err = %v, want ErrNoTrunk", err)
	}
	wantBytes(t, plan, "no trunk", "- [ ] 1.1 One\n")
}

// --plan must name a dated plan in the repo's plans home, the only place landing looks the trailer's slug up.
func TestTaskTrailersRefuseUndiscoverablePlan(t *testing.T) {
	hermetic(t)
	repo := gitRepo(t, "main")
	outside := filepath.Join(t.TempDir(), "2026-11-18-outside.md")
	undated := filepath.Join(Home(repo), "notes.md")
	writeFile(t, outside, "- [ ] 1.1 One\n")
	writeFile(t, undated, "- [ ] 1.1 One\n")
	for _, plan := range []string{outside, undated} {
		if got, _, err := TaskTrailers(repo, plan, []string{"1.1"}); err == nil || !strings.Contains(err.Error(), "not a dated plan in") {
			t.Errorf("%s: got %q, %v, want a refusal", plan, got, err)
		}
	}
}

// A reopened task is announced again, a ticked one forgotten, and the memo never grows past memoCap.
func TestCandidateMemoResetsAndIsCapped(t *testing.T) {
	hermetic(t)
	plan := filepath.Join(t.TempDir(), "2026-11-18-m.md")
	writeFile(t, plan, "- [ ] 1.1 One\n")
	if !announce(plan, "1.1", false) || announce(plan, "1.1", false) {
		t.Fatal("a candidate is announced once")
	}
	if _, err := MarkDone(plan, "1.1", ""); err != nil {
		t.Fatal(err)
	}
	if !announce(plan, "1.1", false) {
		t.Fatal("a ticked task must be forgotten")
	}
	if err := Reopen("", plan, "1.1"); err != nil {
		t.Fatal(err)
	}
	if !announce(plan, "1.1", false) {
		t.Fatal("a reopened task must be announced again")
	}
	seed := make([]string, memoCap-5)
	for i := range seed {
		seed[i] = plan + "\tseed" + strconv.Itoa(i)
	}
	writeMemo(seed)
	for i := range 15 {
		announce(plan, strconv.Itoa(i), false)
	}
	if n := len(readMemo()); n != memoCap {
		t.Fatalf("memo has %d keys, want the cap %d", n, memoCap)
	}
}
