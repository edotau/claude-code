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
	if pid <= 0 {
		return "", fmt.Errorf("invalid process ID %d", pid)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result, err := Run(ctx, Spec{Name: "ps", Args: []string{"-o", "lstart=", "-p", strconv.Itoa(pid)}})
	if err != nil {
		return "", fmt.Errorf("read start time of PID %d: %w", pid, err)
	}
	token := strings.TrimSpace(string(result.Stdout))
	if token == "" {
		return "", fmt.Errorf("no start time for PID %d", pid)
	}
	return token, nil
}

// Alive requires both liveness and the original start token, including when kill(0) reports EPERM.
func Alive(pid int, start string) bool {
	if pid <= 0 || start == "" {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	actual, err := StartTime(pid)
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
