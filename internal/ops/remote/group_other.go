//go:build !unix

package remote

import (
	"errors"
	"os"
	"os/exec"
)

func setGroup(cmd *exec.Cmd) {}

// Without process groups only ssh itself is ended.
func signalGroup(p *os.Process, force bool) error {
	err := p.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
