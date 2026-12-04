//go:build !unix

package opencode

import (
	"errors"
	"os"
	"os/exec"
)

// ownGroup has no process-group equivalent here; signalGroup ends the leader only.
func ownGroup(*exec.Cmd) {}

func signalGroup(cmd *exec.Cmd, _ bool) error {
	if cmd.Process == nil {
		return nil
	}
	err := cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
