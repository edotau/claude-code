//go:build !unix

package claude

import "os/exec"

func groupAttr(*exec.Cmd) {}

// signalGroup kills the leader only; this platform has no process-group signal here.
func signalGroup(cmd *exec.Cmd, _ bool) error { return cmd.Process.Kill() }
