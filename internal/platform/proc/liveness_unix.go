//go:build unix

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// StartTime's token is compared verbatim; a PID alone is not a stable process identity.
func StartTime(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return StartTimeContext(ctx, pid)
}

// StartTimeContext reads the start token with ps bounded by ctx; ps has no children, so killing it suffices.
func StartTimeContext(ctx context.Context, pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid process ID %d", pid)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	// Bound pipe draining after cancellation so the caller's deadline holds.
	cmd.WaitDelay = 5 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read start time of PID %d: %w", pid, errors.Join(ctx.Err(), err))
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", fmt.Errorf("no start time for PID %d", pid)
	}
	return token, nil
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
