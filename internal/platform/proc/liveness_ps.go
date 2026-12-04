//go:build unix && !darwin && !linux

package proc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// startTimeOS reads the start token with ps bounded by ctx on unix systems without a direct reader.
func startTimeOS(ctx context.Context, pid int) (string, error) {
	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.WaitDelay = 5 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read start time of PID %d: %w", pid, errors.Join(ctx.Err(), err))
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		return "", fmt.Errorf("no start time for PID %d", pid)
	}
	return token, nil
}
