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

type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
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
	// Cancellation below signals the group; exec's default cancellation would kill only its leader.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), spec.Name, spec.Args...)
	cmd.Dir, cmd.Env, cmd.Stdin = spec.Dir, spec.Env, spec.Stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// Bound output-pipe draining when descendants retain inherited descriptors after their parent exits.
	cmd.WaitDelay = grace
	prepareCommand(cmd)
	if err := cmd.Start(); err != nil {
		return result, fmt.Errorf("start %q: %w", spec.Name, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	err := waitCommand(ctx, cmd, grace, done)
	result.Stdout, result.Stderr = stdout.Bytes(), stderr.Bytes()
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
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
	termErr := signalProcessGroup(cmd.Process, false)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	var waitErr error
	exited := false
	select {
	case waitErr = <-done:
		exited = true
	case <-timer.C:
	}
	// The leader may exit before descendants, so the group is still killed when Wait has already returned.
	killErr := signalProcessGroup(cmd.Process, true)
	if !exited {
		waitErr = <-done
	}
	return errors.Join(ctx.Err(), termErr, killErr, waitErr)
}
