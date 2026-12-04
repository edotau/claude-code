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

const (
	decisionSchema = 2
	logFlagMax     = 12 // flag names kept per line
	logFlagLen     = 32 // chars kept per flag name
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

// logFlags keeps flag names only: a value may carry a secret or a path the log must not hold.
func logFlags(args []string) []string {
	flags := []string{}
	for _, a := range args {
		if a == "--" || len(flags) == logFlagMax {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		name, _, _ := strings.Cut(a, "=")
		if len(name) > logFlagLen {
			name = name[:logFlagLen]
		}
		flags = append(flags, name)
	}
	return flags
}

// shortCWD is the working directory with the home prefix written as ~.
func shortCWD() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "unknown: " + err.Error() // a deleted cwd still gets its line counted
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
