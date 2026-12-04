//go:build !unix

package pi

import (
	"os"
	"os/exec"
)

func isolate(*exec.Cmd) {}

// signalGroup ends only the leader where process groups are unavailable.
func signalGroup(p *os.Process, _ bool) error { return p.Kill() }
