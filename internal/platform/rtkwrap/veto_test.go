package rtkwrap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVetoRuleLsAll(t *testing.T) {
	for cmd, want := range map[string]string{
		"ls -la d":             "ls-all",
		"ls -A":                "ls-all",
		"ls --all d":           "ls-all",
		"ls --almost-all":      "ls-all",
		"cd x && ls -a":        "ls-all",
		"ls -l d":              "",
		"git branch -D b":      "branch-mutate",
		"git branch -a":        "",
		"git -C d branch":      "",
		"git -c a=b branch -a": "",
		"ls":                   "",
		"git status -sz":       "machine-flag", // a cluster holding -z
		"git status -bz":       "machine-flag",
	} {
		if got := VetoRule(cmd, ""); got != want {
			t.Errorf("VetoRule(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestWrappedAllowsCompound(t *testing.T) {
	c := Call{Bin: "/bin/rtk"}
	if c.Cmd = "rtk git status"; Exception(ClaudeHook, c) != "wrapped" {
		t.Errorf("single wrapped = %q, want wrapped", Exception(ClaudeHook, c))
	}
	if c.Cmd = "rtk git status && git diff"; Exception(ClaudeHook, c) != "" {
		t.Errorf("compound wrapped = %q, want empty", Exception(ClaudeHook, c))
	}
}

func TestLinkedWorktreeOnlyOnClaudeHook(t *testing.T) {
	mainDir, wtDir := t.TempDir(), t.TempDir()
	must(t, os.MkdirAll(filepath.Join(mainDir, ".git", "worktrees", "wt1"), 0o755))
	must(t, os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+filepath.Join(mainDir, ".git", "worktrees", "wt1")+"\n"), 0o644))
	c := Call{Cmd: "git status", CWD: wtDir, Bin: "/bin/rtk"}
	if got := Exception(ClaudeHook, c); got != "linked-worktree" {
		t.Errorf("ClaudeHook linked worktree = %q, want linked-worktree", got)
	}
	for _, s := range []Surface{AgentHook, ModelOutput, Shim} {
		if got := Exception(s, c); got != "" {
			t.Errorf("surface %d linked worktree = %q, want empty", s, got)
		}
	}
}
