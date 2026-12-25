package host

import (
	"os"
	"runtime"
	"strings"
	"sync"
)

// IsWSL reports a Linux kernel running under Windows Subsystem for Linux, read once from /proc/version.
var IsWSL = sync.OnceValue(func() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(data))
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
})
