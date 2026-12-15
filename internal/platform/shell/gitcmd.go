package shell

import (
	"path/filepath"
	"strings"
)

type GitInvocation struct {
	GlobalFlags []string
	RepoDir     string
	Subcommand  string
	Args        []string
	HasFormat   bool
}

var (
	gitValuelessFlags = ParseWordFile(`
--no-pager
--paginate
-p
-P
--literal-pathspecs
--no-literal-pathspecs
--glob-pathspecs
--noglob-pathspecs
--icase-pathspecs
--no-optional-locks
--bare
--no-replace-objects
`)
	gitValueFlags = ParseWordFile(`
-c
--git-dir
--work-tree
--namespace
--super-prefix
--exec-path
--config-env
`)
)

// ParseGit unwraps transparent prefixes and consumes known global options; unknown flags fail closed.
func ParseGit(words []string) (GitInvocation, bool) {
	unwrapped := Unwrap(words)
	if unwrapped.Base != "git" {
		return GitInvocation{}, false
	}
	var inv GitInvocation
	args := unwrapped.Args
	for len(args) > 0 {
		w := args[0]
		if w == "--" {
			inv.GlobalFlags = append(inv.GlobalFlags, w)
			args = args[1:]
			break
		}
		if !strings.HasPrefix(w, "-") {
			break
		}
		next, ok := consumeGitGlobalFlag(args, &inv)
		if !ok {
			return GitInvocation{}, false
		}
		args = next
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return GitInvocation{}, false
	}
	inv.Subcommand = args[0]
	if len(args) > 1 {
		inv.Args = args[1:]
	}
	inv.HasFormat = hasGitFormatFlag(inv.Args)
	return inv, true
}

func consumeGitGlobalFlag(args []string, inv *GitInvocation) ([]string, bool) {
	w := args[0]
	if w == "-C" {
		if len(args) < 2 {
			return nil, false
		}
		inv.GlobalFlags = append(inv.GlobalFlags, w, args[1])
		inv.RepoDir = joinRepoDir(inv.RepoDir, args[1])
		return args[2:], true
	}
	if strings.HasPrefix(w, "-C") && len(w) > 2 {
		inv.GlobalFlags = append(inv.GlobalFlags, w)
		inv.RepoDir = joinRepoDir(inv.RepoDir, w[2:])
		return args[1:], true
	}
	if gitValuelessFlags.Has(w) || hasAttachedGitGlobal(w) {
		inv.GlobalFlags = append(inv.GlobalFlags, w)
		return args[1:], true
	}
	if gitValueFlags.Has(w) {
		if len(args) < 2 {
			return nil, false
		}
		inv.GlobalFlags = append(inv.GlobalFlags, w, args[1])
		return args[2:], true
	}
	return nil, false
}

func hasAttachedGitGlobal(w string) bool {
	if strings.HasPrefix(w, "-c") && len(w) > 2 {
		return true
	}
	name, _, ok := strings.Cut(w, "=")
	return ok && gitValueFlags.Has(name)
}

func joinRepoDir(base, next string) string {
	if base == "" || filepath.IsAbs(next) {
		return next
	}
	return filepath.Join(base, next)
}

func hasGitFormatFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-f" || a == "--format" || a == "--pretty" {
			return true
		}
		if strings.HasPrefix(a, "--format=") || strings.HasPrefix(a, "--pretty=") {
			return true
		}
	}
	return false
}
