package scan

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
)

// realBranchFirst is what to do instead; a denied session reads it and continues from there.
const realBranchFirst = "new work needs a real branch first. Ask the user whether it starts fresh from main or from " +
	"the head of the current branch, run `claude-code worktree create <name> --from main|current`, then work in the " +
	"path it prints (EnterWorktree takes it as `path`). A run that already has its branch passes `--base <branch>`"

// branchCheck refuses a worktree made around `worktree create` (owner, 2026-12-15); entering one is allowed.
func (*source) branchCheck(_ event.HookInput, c call) (event.PermissionVerdict, string) {
	if c.tool == "EnterWorktree" {
		if path, _ := c.input["path"].(string); strings.TrimSpace(path) == "" {
			return event.VerdictDeny, realBranchFirst
		}
		return "", ""
	}
	for _, cmd := range c.commands {
		if makesWorktreeBranch(strings.Fields(cmd), c) {
			return event.VerdictDeny, realBranchFirst
		}
	}
	return "", ""
}

// makesWorktreeBranch reports a `git worktree add` outside /tmp that creates a branch, named or implied by its path.
func makesWorktreeBranch(words []string, c call) bool {
	if len(words) < 4 || words[0] != "git" || words[1] != "worktree" || words[2] != "add" {
		return false
	}
	var named, detached bool
	var positional []string
	for args := words[3:]; len(args) > 0; args = args[1:] {
		switch a := args[0]; {
		case a == "-b" || a == "-B":
			named = true
			args = args[min(1, len(args)-1):]
		case a == "--reason":
			args = args[min(1, len(args)-1):]
		case a == "-d" || a == "--detach":
			detached = true
		case a == "--orphan" || strings.HasPrefix(a, "-b") || strings.HasPrefix(a, "-B"):
			named = true
		case !strings.HasPrefix(a, "-"):
			positional = append(positional, a)
		}
	}
	if len(positional) == 0 || underTmp(absolute(positional[0], c.cwd, c.home)) {
		return false
	}
	return named || (!detached && len(positional) == 1)
}
