//go:build unix

package proxy

import (
	"syscall"

	"github.com/edotau/claude-code/internal/platform/proc"
)

var alive = proc.Alive

func terminate(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }

func kill(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }

// denyDump makes the process non-dumpable where the OS offers it (linux); nil elsewhere.
var denyDump = func() error { return nil }

// noCoreDump sets the core size limit to zero, soft and hard, and marks the process non-dumpable; either failing fails.
func noCoreDump() error {
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return err
	}
	return denyDump()
}
