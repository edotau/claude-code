package rewrite

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
)

const (
	bashDefaultTimeout = 120 * time.Second
	bashMaxTimeout     = 10 * time.Minute
	timeoutMargin      = 10 * time.Second
)

// timeoutPlan is the Bash timeout decision for one call; Set is false when the call's own value suffices.
type timeoutPlan struct {
	Want   time.Duration
	Set    bool
	Advice string
}

// planTimeout decides whether a foreground dispatch/wait call needs a larger Bash timeout.
func planTimeout(in event.HookInput, cmd string) timeoutPlan {
	if runsInBackground(in.ToolInput) {
		return timeoutPlan{}
	}
	want, ok := wantedTimeout(cmd)
	if !ok || want <= callTimeout(in.ToolInput) {
		return timeoutPlan{}
	}
	if in.PermissionMode == "auto" {
		return timeoutPlan{Advice: fmt.Sprintf(
			"rewrite: this call needs Bash timeout %d ms; set it or use run_in_background", want.Milliseconds())}
	}
	return timeoutPlan{Want: want, Set: true}
}

// wantedTimeout sums the --timeout of foreground dispatch/wait segments plus a margin, capped at the Bash maximum.
func wantedTimeout(cmd string) (time.Duration, bool) {
	segs, err := shell.SplitSegments(cmd)
	if err != nil {
		return 0, false
	}
	var sum time.Duration
	found := false
	for _, seg := range segs {
		if d, ok := segmentTimeout(seg.Words); ok {
			sum += d
			found = true
		}
	}
	if !found {
		return 0, false
	}
	return min(sum+timeoutMargin, bashMaxTimeout), true
}

// segmentTimeout reads --timeout from one `claude-code agents dispatch|wait` segment; a background dispatch is skipped.
// A wait with no --timeout (CLI default 30m) or --timeout 0 (no limit) wants the Bash maximum.
func segmentTimeout(words []string) (time.Duration, bool) {
	u := shell.Unwrap(words)
	if u.Base == "rtk" {
		u = shell.Unwrap(u.Args)
	}
	if len(u.Args) < 2 || !isClaudeCode(u.Program) || u.Args[0] != "agents" {
		return 0, false
	}
	verb, args := u.Args[1], u.Args[2:]
	if verb != "dispatch" && verb != "wait" {
		return 0, false
	}
	var timeout time.Duration
	seen, valid := false, false
scan:
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			break scan
		case verb == "dispatch" && arg == "--background":
			return 0, false
		case arg == "--timeout" && i+1 < len(args):
			timeout, valid = parseTimeout(args[i+1])
			seen = true
			i++
		case strings.HasPrefix(arg, "--timeout="):
			timeout, valid = parseTimeout(strings.TrimPrefix(arg, "--timeout="))
			seen = true
		}
	}
	switch {
	case seen && !valid:
		return 0, false
	case verb == "wait" && (!seen || timeout == 0):
		return bashMaxTimeout, true
	}
	return timeout, timeout > 0
}

func parseTimeout(v string) (time.Duration, bool) {
	d, err := time.ParseDuration(v)
	return d, err == nil && d >= 0
}

func isClaudeCode(word string) bool {
	return word == "claude-code" || strings.HasSuffix(word, "/claude-code")
}

// callTimeout is the call's own Bash timeout; absent or malformed reads as the 2-minute default.
func callTimeout(toolInput map[string]any) time.Duration {
	switch v := toolInput["timeout"].(type) {
	case float64:
		if v > 0 {
			return time.Duration(v * float64(time.Millisecond))
		}
	case string:
		if ms, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && ms > 0 {
			return time.Duration(ms * float64(time.Millisecond))
		}
	}
	return bashDefaultTimeout
}

// runsInBackground reads run_in_background as a boolean or a boolean string.
func runsInBackground(toolInput map[string]any) bool {
	switch v := toolInput["run_in_background"].(type) {
	case bool:
		return v
	case string:
		bg, _ := strconv.ParseBool(strings.TrimSpace(v))
		return bg
	}
	return false
}
