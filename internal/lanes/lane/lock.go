// Package lane manages high-concurrency git worktree lanes with zero config.lock and zero global ledger.
package lane

import (
	"fmt"
	"strconv"
	"strings"
)

// LockPrefix marks worktree locks managed by the lanes subsystem.
const LockPrefix = "lanes:"

// LockInfo describes a parsed git worktree lock reason.
type LockInfo struct {
	Raw       string
	Managed   bool
	PID       int
	StartUnix int64
	Agent     string
}

// FormatLockReason formats a lanes-managed worktree lock reason string.
func FormatLockReason(pid int, startUnix int64, agent string) string {
	return fmt.Sprintf("%spid=%d:start=%d:agent=%s", LockPrefix, pid, startUnix, agent)
}

// ParseLockReason parses a worktree lock reason, setting Managed=true only if it starts with LockPrefix.
func ParseLockReason(reason string) LockInfo {
	reason = strings.TrimSpace(reason)
	info := LockInfo{Raw: reason}
	rest, ok := strings.CutPrefix(reason, LockPrefix)
	if !ok {
		return info
	}
	info.Managed = true
	if idx := strings.Index(rest, ":agent="); idx >= 0 {
		info.Agent = rest[idx+len(":agent="):]
		rest = rest[:idx]
	} else if after, ok := strings.CutPrefix(rest, "agent="); ok {
		info.Agent = after
		return info
	}
	for part := range strings.SplitSeq(rest, ":") {
		parseLockField(&info, part)
	}
	return info
}

func parseLockField(info *LockInfo, part string) {
	k, v, ok := strings.Cut(part, "=")
	if !ok {
		return
	}
	switch k {
	case "pid":
		if n, err := strconv.Atoi(v); err == nil {
			info.PID = n
		}
	case "start":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			info.StartUnix = n
		}
	case "agent":
		info.Agent = v
	}
}
