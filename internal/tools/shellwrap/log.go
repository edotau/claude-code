package shellwrap

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Surface is where a decision was made; only the PATH shim appends to the decision log.
type Surface string

const SurfaceShim Surface = "shim"

// longChars are the characters a logged long option may hold.
const longChars = "abcdefghijklmnopqrstuvwxyz0123456789-"

// Decision log limits: schema version, flag names kept per line, and chars kept per flag name.
const (
	decisionSchema = 2
	logFlagMax     = 12
	logFlagLen     = 32
)

// Decision is one line of the append-only decision log (shell-decisions v2); flag values are never stored.
type Decision struct {
	Schema  int         `json:"schema"`
	At      time.Time   `json:"at"`
	Surface Surface     `json:"surface"`
	Tool    Tool        `json:"tool"`
	Verdict WrapVerdict `json:"verdict"`
	Reason  ReasonCode  `json:"reason,omitempty"`
	Rule    RuleID      `json:"rule,omitempty"`
	CWD     string      `json:"cwd"`
	Flags   []string    `json:"flags"`
	Argc    int         `json:"argc"`
	PID     int         `json:"pid"`
}

// NewDecision builds a shim log line for tool and its argv tail.
func NewDecision(tool string, args []string, verdict WrapVerdict, reason ReasonCode, rule RuleID) Decision {
	return Decision{
		Schema: decisionSchema, At: time.Now().UTC(), Surface: SurfaceShim, Tool: Tool(tool),
		Verdict: verdict, Reason: reason, Rule: rule, CWD: shortCWD(), Flags: logFlags(args), Argc: len(args),
		PID: os.Getpid(),
	}
}

// DecisionLogPath is the shim's decision log under the state directory.
func DecisionLogPath() string {
	return filepath.Join(paths.StateDir(), "shellwrap", "decisions.jsonl")
}

// AppendDecision appends d as one JSON line to path.
func AppendDecision(path string, d Decision) error {
	line, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("encode decision: %w", err)
	}
	return fsx.AppendLine(path, line, 0o600)
}

// logFlags keeps option names only: a long name up to "=" in strict shape, a short option cut to its letter.
func logFlags(args []string) []string {
	flags := []string{}
	for _, a := range args {
		if a == "--" || len(flags) == logFlagMax {
			break
		}
		if name := optionName(a); name != "" {
			flags = append(flags, name)
		}
	}
	return flags
}

// optionName is the loggable name of arg, or "" when arg is no recognized option; attached values never survive.
func optionName(arg string) string {
	if len(arg) < 2 || arg[0] != '-' {
		return ""
	}
	if arg[1] != '-' {
		if c := arg[1] | 0x20; c >= 'a' && c <= 'z' {
			return arg[:2]
		}
		return ""
	}
	name, _, _ := strings.Cut(arg, "=")
	if len(name) <= 2 || len(name) > logFlagLen || strings.TrimLeft(name[2:], longChars) != "" {
		return ""
	}
	return name
}

// shortCWD is the working directory with the home prefix written as ~.
func shortCWD() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "unknown: " + err.Error()
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return cwd
	}
	if rest, ok := strings.CutPrefix(cwd, home); ok && (rest == "" || rest[0] == '/') {
		return "~" + rest
	}
	return cwd
}
