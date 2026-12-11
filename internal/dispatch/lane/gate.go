package lane

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// GateResult retains command failure output and elapsed wall time; ExitCode is -1 if no exit was observed.
type GateResult struct {
	Passed   bool          `json:"passed"`
	Elapsed  time.Duration `json:"elapsed"`
	Output   string        `json:"output"`
	ExitCode int           `json:"exit_code"`
}

// RunGate executes build+vet or a trusted shell command; nonzero exits fail GateResult, startup/cancel return errors.
func RunGate(ctx context.Context, dir string, command ...string) (GateResult, error) {
	if len(command) > 1 {
		return GateResult{ExitCode: -1}, errors.New("lane gate accepts at most one configured shell command")
	}
	start := time.Now()
	specs := []proc.Spec{
		{Dir: dir, Name: "go", Args: []string{"build", "./..."}},
		{Dir: dir, Name: "go", Args: []string{"vet", "./..."}},
	}
	if len(command) == 1 && strings.TrimSpace(command[0]) != "" {
		specs = []proc.Spec{{Dir: dir, Name: "sh", Args: []string{"-c", command[0]}}}
	}
	result := GateResult{ExitCode: -1}
	for _, spec := range specs {
		run, err := proc.Run(ctx, spec)
		result.Output += string(run.Stdout) + string(run.Stderr)
		result.ExitCode, result.Elapsed = run.ExitCode, time.Since(start)
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if err != nil {
			if run.ExitCode <= 0 {
				return result, err
			}
			return result, nil
		}
	}
	result.Passed = true
	return result, nil
}
