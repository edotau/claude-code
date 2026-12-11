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

// PIDAlive reports whether pid is alive on non-Unix platforms (best-effort false without OS handle probe).
func PIDAlive(_ int) bool {
	return false
}

// PIDDead reports whether pid is known to be gone on non-Unix platforms.
func PIDDead(_ int) bool {
	return false
}

// PrepareGroup is a no-op on non-Unix platforms without POSIX process groups.
func PrepareGroup(*exec.Cmd) {}

// PrepareDetached is a no-op on non-Unix platforms without POSIX sessions.
func PrepareDetached(*exec.Cmd) {}

// SignalGroup kills the leader process on non-Unix platforms.
func SignalGroup(process *os.Process, _ bool) error {
	return TerminateProcess(process)
}

// TerminateProcess terminates process on non-Unix platforms where SIGTERM is unsupported.
func TerminateProcess(process *os.Process) error {
	if process == nil {
		return nil
	}
	err := process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
