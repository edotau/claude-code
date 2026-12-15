package scan

import (
	"path"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
)

// writeCommands change files whatever their arguments; readers such as cat, grep and git log are not listed.
var writeCommands = []string{
	"rm", "rmdir", "mv", "cp", "mkdir", "touch", "tee", "ln", "chmod", "chown", "truncate", "dd", "install",
	"patch", "rsync", "unlink", "shred",
}

// gitWrites are the git subcommands that change the worktree, the index or refs.
var gitWrites = []string{
	"add", "commit", "checkout", "switch", "reset", "restore", "rm", "mv", "stash", "merge", "rebase", "cherry-pick",
	"revert", "apply", "am", "push", "pull", "clean", "tag", "worktree", "init", "clone", "fetch", "gc", "prune",
}

// readOnlyCheck refuses writes from a read-only dispatch (owner, 2026-12-15): file edits and writing shell commands.
func (s *source) readOnlyCheck(in event.HookInput, c call) (event.PermissionVerdict, string) {
	if s.getenv(event.ReadOnlyEnv) != "1" && in.PermissionMode != "plan" {
		return "", ""
	}
	switch c.kind {
	case kindWrite:
		if len(c.paths) > 0 && !slices.ContainsFunc(c.paths, func(p string) bool { return !underTmp(p) }) {
			return "", ""
		}
		return event.VerdictDeny, "a read-only dispatch does not edit files"
	case kindBash:
		cmd, _ := in.ToolCommand()
		if what := shellWrite(cmd, c.cwd); what != "" {
			return event.VerdictDeny, "a read-only dispatch does not run commands that write: " + what
		}
	}
	return "", ""
}

// shellWrite names the first part of cmd that writes outside /tmp, or "" when every segment only reads.
func shellWrite(cmd, cwd string) string {
	if bashInTmp(cmd, cwd) {
		return ""
	}
	segments, err := shell.SplitSegments(cmd)
	if err != nil {
		return "a command the gate cannot read"
	}
	for _, seg := range segments {
		if what := segmentWrite(seg); what != "" {
			return what
		}
	}
	return ""
}

// segmentWrite names a write in one segment: an output redirect to a file, or a command that writes.
func segmentWrite(seg shell.Segment) string {
	for i, t := range seg.Tokens {
		if t.Kind != shell.TokenRedirect || !strings.Contains(t.Raw, ">") {
			continue
		}
		target := ""
		if i+1 < len(seg.Tokens) {
			target = seg.Tokens[i+1].Text
		}
		if fdDupRedirect(t.Raw, target) {
			continue
		}
		if _, after, ok := strings.Cut(t.Raw, ">&"); ok && after != "" {
			target = after
		}
		if target != "/dev/null" && !underTmp(target) {
			return t.Raw + " " + target
		}
	}
	if len(seg.Words) == 0 {
		return ""
	}
	name, args := path.Base(seg.Words[0]), seg.Words[1:]
	switch sub := gitSubcommand(args); {
	case slices.Contains(writeCommands, name):
		return name
	case (name == "sed" || name == "perl") && slices.ContainsFunc(args, inPlaceFlag):
		return name + " -i"
	case name == "git" && slices.Contains(gitWrites, sub):
		return "git " + sub
	}
	return ""
}

func inPlaceFlag(arg string) bool {
	return strings.HasPrefix(arg, "-i") || arg == "--in-place"
}

// fdDupRedirect reports whether raw is a file-descriptor duplication or close (such as 2>&1 or >&-).
func fdDupRedirect(raw, next string) bool {
	_, after, ok := strings.Cut(raw, ">&")
	if !ok {
		return false
	}
	if after != "" {
		return isFDTarget(after)
	}
	return isFDTarget(next)
}

func isFDTarget(s string) bool {
	if s == "-" {
		return true
	}
	s = strings.TrimSuffix(s, "-")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// gitSubcommand skips global options such as -C dir and -c key=value to the subcommand word.
func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-C" || a == "-c":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}
