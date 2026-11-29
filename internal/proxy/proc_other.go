//go:build !unix

package proxy

import "os"

// alive reports a live pid: on Windows FindProcess fails once the process object is gone.
var alive = func(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}

func kill(pid int) error { return terminate(pid) }

// noCoreDump has no core limit to set here; StartMask never serves on these platforms.
func noCoreDump() error { return nil }

func terminate(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = p.Release() }() // an open handle keeps the exited process object, so alive() would stay true
	return p.Kill()
}
