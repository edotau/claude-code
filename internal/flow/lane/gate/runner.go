// Package gate runs lane readiness commands without review-verdict or missing-test gates.
package gate

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// Result retains command failure output as well as elapsed wall time; ExitCode is -1 if no exit was observed.
type Result struct {
	Passed   bool          `json:"passed"`
	Elapsed  time.Duration `json:"elapsed"`
	Output   string        `json:"output"`
	ExitCode int           `json:"exit_code"`
}

// Run executes build+vet or a trusted shell command; nonzero exits fail Result, startup/cancel errors return errors.
func Run(ctx context.Context, dir string, command ...string) (Result, error) {
	if len(command) > 1 {
		return Result{ExitCode: -1}, errors.New("lane gate accepts at most one configured shell command")
	}
	start := time.Now()
	specs := []proc.Spec{
		{Dir: dir, Name: "go", Args: []string{"build", "./..."}},
		{Dir: dir, Name: "go", Args: []string{"vet", "./..."}},
	}
	if len(command) == 1 && strings.TrimSpace(command[0]) != "" {
		specs = []proc.Spec{{Dir: dir, Name: "sh", Args: []string{"-c", command[0]}}}
	}
	result := Result{ExitCode: -1}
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
