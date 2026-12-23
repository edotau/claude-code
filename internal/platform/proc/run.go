package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"time"
)

type Spec struct {
	Dir   string
	Name  string
	Args  []string
	Env   []string
	Stdin io.Reader
	Grace time.Duration
}

// Result is what a finished child left; MaxRSS is its peak resident memory in bytes, 0 where the OS reports none.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	MaxRSS   int64
}

// Run owns the child and its Unix process group until completion or cancellation cleanup.
func Run(ctx context.Context, spec Spec) (Result, error) {
	result := Result{ExitCode: -1}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	grace := spec.Grace
	if grace <= 0 {
		grace = 2 * time.Second
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), spec.Name, spec.Args...)
	cmd.Dir, cmd.Env, cmd.Stdin = spec.Dir, spec.Env, spec.Stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = grace
	PrepareGroup(cmd)
	if err := cmd.Start(); err != nil {
		return result, fmt.Errorf("start %q: %w", spec.Name, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	err := waitCommand(ctx, cmd, grace, done)
	result.Stdout, result.Stderr = stdout.Bytes(), stderr.Bytes()
	if cmd.ProcessState != nil {
		result.ExitCode, result.MaxRSS = cmd.ProcessState.ExitCode(), maxRSS(cmd.ProcessState)
	}
	if err != nil {
		return result, fmt.Errorf("run %q: %w", spec.Name, err)
	}
	return result, nil
}

func waitCommand(ctx context.Context, cmd *exec.Cmd, grace time.Duration, done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	termErr := SignalGroup(cmd.Process, false)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	var waitErr error
	exited := false
	select {
	case waitErr = <-done:
		exited = true
	case <-timer.C:
	}
	killErr := SignalGroup(cmd.Process, true)
	if !exited {
		waitErr = <-done
	}
	return errors.Join(ctx.Err(), termErr, killErr, waitErr)
}

// BashEnvLoaded marks the launch's BASH_ENV profile loader done, for children of a process whose env already holds it.
const BashEnvLoaded = "AGY_BASH_ENV_LOADED=1"
