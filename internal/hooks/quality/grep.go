package quality

import (
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
)

const grepNoMatch = "Exit code 1 from grep, rg or git grep means no match was found, not that the command failed."

// grepNote adds the no-match context when a failed Bash call ended in a grep-like stage that exited 1.
func grepNote(in event.HookInput, allow event.HookDecision) event.HookDecision {
	if in.ToolName != "Bash" || !exitCodeOne(in.Error) {
		return allow
	}
	cmd, _ := in.ToolCommand()
	if !endsInGrep(cmd) {
		return allow
	}
	allow.Action, allow.AdditionalContext = event.ActionContext, grepNoMatch
	return allow
}

func exitCodeOne(text string) bool {
	first, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(first) == "Exit code 1"
}

// endsInGrep checks the last stage of the last command segment, looking through an rtk or rtk bypass prefix.
func endsInGrep(cmd string) bool {
	segs, err := shell.SplitSegments(cmd)
	if err != nil || len(segs) == 0 {
		return false
	}
	// Op names the operator after a segment: an && before the last list's grep means an earlier exit 1 skipped it.
	for _, seg := range slices.Backward(segs[:len(segs)-1]) {
		if seg.Op == ";" || seg.Op == "\n" || seg.Op == "&" {
			break
		}
		if seg.Op == "&&" {
			return false
		}
	}
	words := segs[len(segs)-1].Words
	if len(words) > 0 && words[0] == "rtk" {
		words = words[1:]
	}
	if len(words) > 0 && words[0] == "bypass" { // `rtk bypass rg` is the uncut form of the same tool
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	switch words[0] {
	case "grep", "rg":
		return true
	case "git":
		return len(words) > 1 && words[1] == "grep"
	}
	return false
}
