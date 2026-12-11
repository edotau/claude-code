//go:build unix

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// StartTime's token is compared verbatim; a PID alone is not a stable process identity.
func StartTime(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return StartTimeContext(ctx, pid)
}

// StartTimeContext reads the process start token bounded by ctx, using direct OS queries when available.
func StartTimeContext(ctx context.Context, pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid process ID %d", pid)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return startTimeOS(ctx, pid)
}

// Alive requires both liveness and the original start token, including when kill(0) reports EPERM.
func Alive(pid int, start string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return AliveContext(ctx, pid, start)
}

// AliveContext is Alive with the start-token probe bounded by ctx; a deadline miss reports not alive.
func AliveContext(ctx context.Context, pid int, start string) bool {
	if pid <= 0 || start == "" {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	actual, err := StartTimeContext(ctx, pid)
	return err == nil && actual == start
}

// PIDAlive reports whether pid is currently alive without checking a start token.
func PIDAlive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) == nil
}

// PIDDead reports whether pid is gone (ESRCH); EPERM means it still runs as another user.
func PIDDead(pid int) bool {
	return pid > 0 && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// PrepareGroup puts cmd in its own process group so one signal reaches its descendants.
func PrepareGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// PrepareDetached starts cmd in a new session so it survives the parent's controlling terminal.
func PrepareDetached(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// SignalGroup sends SIGTERM, or SIGKILL when force, to the process's whole group.
func SignalGroup(process *os.Process, force bool) error {
	if process == nil {
		return nil
	}
	return signalPIDGroup(process.Pid, force)
}

func signalPIDGroup(pid int, force bool) error {
	if pid <= 1 {
		return nil
	}
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	err := syscall.Kill(-pid, signal)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// TerminateProcess sends SIGTERM to process alone, synchronized with Wait via os.Process.Signal.
func TerminateProcess(process *os.Process) error {
	if process == nil {
		return nil
	}
	err := process.Signal(syscall.SIGTERM)
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
