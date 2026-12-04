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
	gitReadOnlySubcmds = ParseWordFile(`
status
log
diff
show
rev-parse
ls-files
grep
blame
describe
shortlog
cat-file
ls-tree
ls-remote
for-each-ref
name-rev
merge-base
diff-files
diff-index
diff-tree
show-ref
show-branch
verify-commit
verify-tag
count-objects
whatchanged
`)
	gitBranchMutateFlags = ParseWordFile(`
-d
-D
-m
-M
-c
-C
-f
-u
--delete
--move
--copy
--force
--set-upstream-to
--unset-upstream
--edit-description
--create-reflog
`)
	gitBranchQueryFlags = ParseWordFile(`
-l
--list
-a
--all
-r
--remotes
-v
-vv
--verbose
--contains
--no-contains
--merged
--no-merged
--points-at
--show-current
--format
`)
	gitTagMutateFlags = ParseWordFile(`
-d
--delete
-a
--annotate
-s
--sign
-u
--local-user
-f
--force
-m
--message
-F
--file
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

// IsGitReadOnly accepts either a bare subcommand token or a subcommand with flags such as "tag -l".
func IsGitReadOnly(subcmd string) bool {
	fields := strings.Fields(subcmd)
	if len(fields) == 0 {
		return false
	}
	sub, args := fields[0], fields[1:]
	if inv, ok := ParseGit(fields); ok {
		sub, args = inv.Subcommand, inv.Args
	}
	if gitReadOnlySubcmds.Has(sub) {
		return true
	}
	switch sub {
	case "branch":
		return isBranchReadOnly(args)
	case "tag":
		return isTagReadOnly(args)
	default:
		return false
	}
}

func isBranchReadOnly(args []string) bool {
	if len(args) == 0 {
		return true
	}
	hasQueryFlag := false
	hasPositional := false
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		if gitBranchMutateFlags.Has(name) || hasShortCluster(a, "dDmMcCfu") {
			return false
		}
		if gitBranchQueryFlags.Has(name) || hasShortCluster(a, "larv") {
			hasQueryFlag = true
			continue
		}
		if !strings.HasPrefix(a, "-") {
			hasPositional = true
		}
	}
	return !hasPositional || hasQueryFlag
}

func isTagReadOnly(args []string) bool {
	hasList := false
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		if gitTagMutateFlags.Has(name) || hasShortCluster(a, "dasufmF") {
			return false
		}
		if a == "-l" || a == "--list" || a == "-v" || a == "--verify" || strings.HasPrefix(a, "-l") {
			hasList = true
		}
	}
	return hasList
}

func hasShortCluster(arg, chars string) bool {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return false
	}
	return strings.ContainsAny(arg[1:], chars)
}
