//go:build !unix

package hook

import "os/exec"

// groupIsolate is a no-op where process groups are unavailable; exec's default Cancel kills the process.
func groupIsolate(*exec.Cmd) {}
