//go:build !unix

package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

func StartTime(pid int) (string, error) {
	return "", fmt.Errorf("process start tokens unsupported on %s", runtime.GOOS)
}

func StartTimeContext(_ context.Context, pid int) (string, error) {
	return StartTime(pid)
}

func Alive(pid int, start string) bool {
	return false
}

func AliveContext(_ context.Context, pid int, start string) bool {
	return false
}

func prepareCommand(cmd *exec.Cmd) {}

// Non-Unix systems have no portable stdlib process-group signal operation.
func signalProcessGroup(process *os.Process, force bool) error {
	err := process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
