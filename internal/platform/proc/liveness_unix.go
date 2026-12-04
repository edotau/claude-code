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

func prepareCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalProcessGroup(process *os.Process, force bool) error {
	signal := syscall.SIGTERM
	if force {
		signal = syscall.SIGKILL
	}
	err := syscall.Kill(-process.Pid, signal)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
