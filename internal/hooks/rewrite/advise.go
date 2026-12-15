package rewrite

import (
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
)

var zshOnlyTokens = []string{"setopt", "unsetopt", "zmodload", "autoload", "compdef", "typeset -A"}

// rewriteZshWrapper swaps a simple leading zsh -c wrapper to bash -c when no zsh-only builtin is present.
func rewriteZshWrapper(cmd string, codeMode bool) (string, string, bool) {
	if codeMode {
		return cmd, "", false
	}
	trimmed := strings.TrimLeft(cmd, " \t")
	prefix := cmd[:len(cmd)-len(trimmed)]
	for _, token := range zshOnlyTokens {
		if strings.Contains(trimmed, token) {
			return cmd, "", false
		}
	}
	for _, lead := range []string{"zsh -c ", "/bin/zsh -c "} {
		if rest, ok := strings.CutPrefix(trimmed, lead); ok && strings.TrimSpace(rest) != "" {
			return prefix + "bash -c " + rest, "rewrite: replaced zsh -c with bash -c (rules/tools.md)", true
		}
	}
	return cmd, "", false
}

// adviseBashRules returns once-per-window advisories for zsh, standalone file reads, and fan-out pool defaults.
func (h *handler) adviseBashRules(in event.HookInput, cmd string, zshRewritten bool) string {
	segs, err := shell.SplitSegments(cmd)
	if err != nil || len(segs) == 0 {
		return ""
	}
	var notes []string
	if !zshRewritten && hasZshSegment(segs) && h.claimAdvice(in, "rewrite:no-zsh") {
		notes = append(notes, "rewrite: standardize shell commands on bash or POSIX sh instead of zsh (rules/tools.md)")
	}
	if isSingleFileReadCmd(cmd, segs) && h.claimAdvice(in, "rewrite:prefer-read") {
		notes = append(notes, "rewrite: prefer the Read tool (or graph_slice / ctx_search) over standalone cat/head/tail for reading a single file (rules/tools.md)")
	}
	if needsDatabricksPool(segs) && h.claimAdvice(in, "rewrite:fanout-pool-databricks") {
		notes = append(notes, "rewrite: fan-out 'agents dispatch' lacks --pool databricks (owner default, rules/agents-providers.md)")
	}
	return strings.Join(notes, "\n")
}

func hasZshSegment(segs []shell.Segment) bool {
	for _, seg := range segs {
		if shell.Unwrap(seg.Words).Base == "zsh" {
			return true
		}
	}
	return false
}

func isSingleFileReadCmd(cmd string, segs []shell.Segment) bool {
	if len(segs) != 1 || segs[0].HasRedirect || segs[0].HasSubshell || segs[0].HasHeredoc {
		return false
	}
	if strings.ContainsAny(cmd, "|><\n") {
		return false
	}
	u := shell.Unwrap(segs[0].Words)
	if u.Base != "cat" && u.Base != "head" && u.Base != "tail" {
		return false
	}
	var files []string
	skipNext := false
	for _, arg := range u.Args {
		if skipNext {
			skipNext = false
			continue
		}
		if u.Base == "tail" && (arg == "-f" || arg == "-F" || arg == "--follow" || strings.HasPrefix(arg, "--follow=")) {
			return false
		}
		if arg == "-n" || arg == "-c" {
			skipNext = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		files = append(files, arg)
	}
	if len(files) != 1 {
		return false
	}
	target := files[0]
	return target != "" && target != "-" && !strings.HasPrefix(target, "/dev/") && !strings.ContainsAny(target, "*?[")
}

func needsDatabricksPool(segs []shell.Segment) bool {
	dispatches := 0
	missingPool := false
	fanOut := false
	for _, seg := range segs {
		isDisp, segFanOut, hasTarget := inspectDispatchSegment(seg.Words)
		if !isDisp {
			continue
		}
		dispatches++
		if segFanOut {
			fanOut = true
		}
		if !hasTarget {
			missingPool = true
		}
	}
	return missingPool && (fanOut || dispatches >= 2)
}

func inspectDispatchSegment(words []string) (isDispatch, isFanOut, hasTarget bool) {
	u := shell.Unwrap(words)
	if u.Base == "rtk" {
		u = shell.Unwrap(u.Args)
	}
	if len(u.Args) < 2 || filepath.Base(u.Program) != "claude-code" || u.Args[0] != "agents" || u.Args[1] != "dispatch" {
		return false, false, false
	}
	briefs := 0
	args := u.Args[2:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--pool" || strings.HasPrefix(arg, "--pool="),
			arg == "--provider" || strings.HasPrefix(arg, "--provider="),
			arg == "--profile" || strings.HasPrefix(arg, "--profile="),
			arg == "--direct":
			hasTarget = true
		case arg == "--mode=goroutines" || (arg == "--mode" && i+1 < len(args) && args[i+1] == "goroutines"),
			arg == "--tasks" || strings.HasPrefix(arg, "--tasks="):
			isFanOut = true
		case arg == "--brief" || strings.HasPrefix(arg, "--brief="):
			briefs++
		}
	}
	return true, isFanOut || briefs >= 2, hasTarget
}
