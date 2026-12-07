package quality

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
)

const grepNoMatch = "Exit code 1 from grep, rg or git grep means no match was found, not that the command failed."

// grepNote adds the no-match context when a failed Bash call ended in a grep-like stage that exited 1.
func grepNote(in event.HookInput, allow event.HookDecision) event.HookDecision {
	if in.ToolName != "Bash" || !exitCodeOne(in.Raw) {
		return allow
	}
	cmd, _ := in.ToolCommand()
	if !endsInGrep(cmd) {
		return allow
	}
	allow.Action, allow.AdditionalContext = event.ActionContext, grepNoMatch
	return allow
}

func exitCodeOne(raw []byte) bool {
	text := rawError(raw)
	first, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(first) == "Exit code 1"
}

// endsInGrep checks the last stage of the last command segment, looking through an rtk or rtk bypass prefix.
func endsInGrep(cmd string) bool {
	segs, err := shell.SplitSegments(cmd)
	if err != nil || len(segs) == 0 {
		return false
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
