//go:build unix

package proc

import (
	"os"
	"runtime"
	"syscall"
)

// maxRSS reads the child's peak resident memory; Darwin reports bytes and the other systems KiB.
func maxRSS(state *os.ProcessState) int64 {
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return int64(usage.Maxrss)
	}
	return int64(usage.Maxrss) * 1024
}
