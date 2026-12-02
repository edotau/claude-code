//go:build unix

package hook

import (
	"os/exec"
	"syscall"
)

// groupIsolate runs cmd in its own process group; cancel sends SIGTERM to the group, WaitDelay kills stragglers.
func groupIsolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
}
