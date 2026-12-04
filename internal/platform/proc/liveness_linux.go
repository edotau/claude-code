//go:build linux

package proc

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// startTimeOS reads field 22 (starttime ticks) from /proc/<pid>/stat without forking ps.
func startTimeOS(_ context.Context, pid int) (string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", fmt.Errorf("read start time of PID %d: %w", pid, err)
	}
	text := string(raw)
	end := strings.LastIndexByte(text, ')')
	if end < 0 || end+2 >= len(text) {
		return "", fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(text[end+2:])
	// Field 3 (state) is index 0 after ") "; field 22 (starttime) is index 19.
	if len(fields) <= 19 || fields[19] == "" {
		return "", fmt.Errorf("no start time for PID %d", pid)
	}
	return fields[19], nil
}
