package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/hosttest"
)

func scmOpts(state, title, bodyFile, sha string) *opts {
	return &opts{state: &state, title: &title, bodyFile: &bodyFile, sha: &sha}
}

// Guards C2: checkArgs rejects bad state, missing title, wrong PR id count, missing body and ambiguous checks target.
func TestCheckArgs(t *testing.T) {
	for _, tc := range []struct {
		name, verb string
		pos        []string
		o          *opts
		wantErr    bool
	}{
		{"list open", "list", nil, scmOpts("open", "", "", ""), false},
		{"list merged", "list", nil, scmOpts("merged", "", "", ""), false},
		{"list bad state", "list", nil, scmOpts("closed", "", "", ""), true},
		{"view one id", "view", []string{"7"}, scmOpts("open", "", "", ""), false},
		{"view no id", "view", nil, scmOpts("open", "", "", ""), true},
		{"diff two ids", "diff", []string{"1", "2"}, scmOpts("open", "", "", ""), true},
		{"create with title", "create", nil, scmOpts("open", "t", "", ""), false},
		{"create without title", "create", nil, scmOpts("open", "", "", ""), true},
		{"comment with body", "comment", []string{"7"}, scmOpts("open", "", "b.md", ""), false},
		{"comment without body", "comment", []string{"7"}, scmOpts("open", "", "", ""), true},
		{"checks by id", "checks", []string{"7"}, scmOpts("open", "", "", ""), false},
		{"checks by sha", "checks", nil, scmOpts("open", "", "", "abc123"), false},
		{"checks neither", "checks", nil, scmOpts("open", "", "", ""), true},
		{"checks both", "checks", []string{"7"}, scmOpts("open", "", "", "abc123"), true},
		{"checks two ids", "checks", []string{"7", "8"}, scmOpts("open", "", "", ""), true},
		{"unknown verb", "merge", nil, scmOpts("open", "", "", ""), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkArgs(tc.verb, tc.pos, tc.o); (got != "") != tc.wantErr {
				t.Errorf("checkArgs(%q, %v) = %q, wantErr %v", tc.verb, tc.pos, got, tc.wantErr)
			}
		})
	}
}

// Guards C2: the PR-id and checks-target helpers hold the same rules when called alone.
func TestCheckPRAndChecksArgs(t *testing.T) {
	if checkPRArgs("view", []string{"1"}, "") != "" || checkPRArgs("view", nil, "") == "" ||
		checkPRArgs("comment", []string{"1"}, "") == "" || checkPRArgs("comment", []string{"1"}, "f") != "" {
		t.Error("checkPRArgs: wrong verdict")
	}
	if checkChecksArgs([]string{"1"}, "") != "" || checkChecksArgs(nil, "s") != "" ||
		checkChecksArgs(nil, "") == "" || checkChecksArgs([]string{"1"}, "s") == "" {
		t.Error("checkChecksArgs: wrong verdict")
	}
}

// Guards C2: cmdScm exits 2 on an unknown verb or unknown `pr` command without touching the network.
func TestCmdScmUnknownVerb(t *testing.T) {
	for _, args := range [][]string{{"merge"}, {"pr", "merge"}} {
		if got := cmdScm(args); got != 2 {
			t.Errorf("cmdScm(%v) = %d, want 2", args, got)
		}
	}
}

// checks --passed prints the newest passed audit head, not HEAD, and lists the later commit as waiting.
func TestChecksPassedPrintsGreenHeadNotHead(t *testing.T) {
	cfgDir(t)
	repo := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1") // the machine's git config stays out
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("commit", "-q", "--allow-empty", "-m", "green")
	green := run("rev-parse", "HEAD")
	run("commit", "-q", "--allow-empty", "-m", "later")
	later := run("rev-parse", "HEAD")
	t.Chdir(repo)
	main, err := worktree.ResolveRepo(".")
	if err != nil {
		t.Fatal(err)
	}
	row := worktree.AuditRow{State: worktree.AuditDone, Ended: 1, RunHead: green}
	row.Repo, row.SHA = main.Main, green
	rows, _ := json.Marshal([]worktree.AuditRow{row})
	if err := os.MkdirAll(worktree.AuditDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree.AuditDir(), "verdicts.json"), rows, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := hosttest.CaptureOutput(t, func() int { return cmdScm([]string{"checks", "--passed"}) })
	if code != 0 || !strings.Contains(out, "passed head: "+green) || strings.Contains(out, "passed head: "+later) ||
		!strings.Contains(out, "waiting for the next run:\n  "+later) {
		t.Fatalf("exit %d, stderr %q, output %q; want passed head %s with %s waiting", code, errOut, out, green, later)
	}
}

// `plan rehome` is gone: the plan command rejects it as an unknown subcommand.
func TestPlanRehomeIsUnknown(t *testing.T) {
	code, _, errOut := hosttest.CaptureOutput(t, func() int { return cmdPlan([]string{"rehome"}) })
	if code != 2 || !strings.Contains(errOut, `unknown subcommand "rehome"`) {
		t.Errorf("plan rehome: exit %d, stderr %q; want 2 and an unknown subcommand", code, errOut)
	}
}
