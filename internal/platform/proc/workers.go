package proc

import (
	"context"
	"os"
	"runtime"
)

const workerScopeEnv = "CLAUDE_CODE_WORKER_SCOPE"

type workerScopeKey struct{}

// WithWorkerScope carries RPC admission metadata; acquisition validates the active slot and state directory.
func WithWorkerScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, workerScopeKey{}, scope)
}

// WorkerScope returns request-scoped admission metadata or the inherited process scope.
func WorkerScope(ctx context.Context) string {
	if scope, ok := ctx.Value(workerScopeKey{}).(string); ok {
		return scope
	}
	return os.Getenv(workerScopeEnv)
}

// WorkerLimit is the shared active-leaf ceiling, independent of idle sessions and per-process GOMAXPROCS.
func WorkerLimit() int {
	return min(16, max(4, runtime.NumCPU()))
}

// AcquireWorker admits active work; nested harness processes inherit a still-active script admission.
func AcquireWorker(ctx context.Context, stateDir string) (func(), error) {
	release, _, err := acquireWorker(ctx, stateDir)
	return release, err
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
	release, scope, err := acquireWorker(ctx, stateDir)
	if err != nil {
		return Result{ExitCode: -1}, err
	}
	defer release()
	if scope != "" {
		if script.Env == nil {
			script.Env = os.Environ()
		}
		script.Env = append(ScrubEnv(script.Env, EnvRules{DropNames: []string{workerScopeEnv}}), workerScopeEnv+"="+scope)
	}
	if script.Interpreter == "go" {
		return RunGoSource(ctx, script.Dir, script.Code, script.File, script.Args, script.Env)
	}
	return Run(ctx, Spec{
		Name: Interpreter(script.Interpreter, script.Dir, script.Env),
		Dir:  script.Dir, Args: script.Args, Env: script.Env,
	})
}
