package rewrite

import (
	"encoding/json"
	"fmt"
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
	if bg, _ := in.ToolInput["run_in_background"].(bool); bg {
		return timeoutPlan{}
	}
	want, ok := wantedTimeout(cmd)
	if !ok || want <= callTimeout(in.ToolInput) {
		return timeoutPlan{}
	}
	if permissionMode(in.Raw) == "auto" {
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
func segmentTimeout(words []string) (time.Duration, bool) {
	if len(words) > 0 && words[0] == "rtk" {
		words = words[1:]
	}
	if len(words) < 3 || !isClaudeCode(words[0]) || words[1] != "agents" {
		return 0, false
	}
	verb, args := words[2], words[3:]
	if verb != "dispatch" && verb != "wait" {
		return 0, false
	}
	var timeout time.Duration
	found := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return timeout, found
		case verb == "dispatch" && arg == "--background":
			return 0, false
		case arg == "--timeout" && i+1 < len(args):
			timeout, found = parseTimeout(args[i+1])
			i++
		case strings.HasPrefix(arg, "--timeout="):
			timeout, found = parseTimeout(strings.TrimPrefix(arg, "--timeout="))
		}
	}
	return timeout, found
}

func parseTimeout(v string) (time.Duration, bool) {
	d, err := time.ParseDuration(v)
	return d, err == nil && d > 0
}

func isClaudeCode(word string) bool {
	return word == "claude-code" || strings.HasSuffix(word, "/claude-code")
}

// callTimeout is the call's own Bash timeout; absent or malformed reads as the 2-minute default.
func callTimeout(toolInput map[string]any) time.Duration {
	if ms, ok := toolInput["timeout"].(float64); ok && ms > 0 {
		return time.Duration(ms * float64(time.Millisecond))
	}
	return bashDefaultTimeout
}

func permissionMode(raw []byte) string {
	var doc struct {
		PermissionMode string `json:"permission_mode"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return doc.PermissionMode
}
