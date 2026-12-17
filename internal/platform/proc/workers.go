package proc

import (
	"context"
	"runtime"
)

// WorkerLimit is the shared active-leaf ceiling, independent of idle sessions and per-process GOMAXPROCS.
func WorkerLimit() int {
	return min(16, max(4, runtime.NumCPU()))
}

// ScriptSpec describes a fresh interpreter invocation admitted through the shared worker budget.
type ScriptSpec struct {
	Interpreter string
	Dir         string
	Code        string
	File        string
	Args        []string
	Env         []string
}

// RunScript shares admission across code mode and context execution, including compilation for Go scripts.
func RunScript(ctx context.Context, stateDir string, script ScriptSpec) (Result, error) {
	release, err := AcquireWorker(ctx, stateDir)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	defer release()
	if script.Interpreter == "go" {
		return RunGoSource(ctx, script.Dir, script.Code, script.File, script.Args, script.Env)
	}
	return Run(ctx, Spec{
		Name: Interpreter(script.Interpreter, script.Dir, script.Env),
		Dir:  script.Dir, Args: script.Args, Env: script.Env,
	})
}
