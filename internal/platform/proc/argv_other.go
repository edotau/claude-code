//go:build !darwin && !linux

package proc

// procArgv returns pid's exact argument vector when the OS exposes one.
func procArgv(int) ([]string, bool) { return nil, false }
