// Package lane manages high-concurrency git worktree lanes with zero config.lock and zero global ledger.
package lane

import (
	"encoding/hex"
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
	PST       string // holder's proc.StartTime token; empty on a lock written before the field existed
	Agent     string
}

// FormatLockReason formats a managed lock reason; pst (proc.StartTime) is hex so its colons survive, empty omits it.
func FormatLockReason(pid int, startUnix int64, pst, agent string) string {
	if pst == "" {
		return fmt.Sprintf("%spid=%d:start=%d:agent=%s", LockPrefix, pid, startUnix, agent)
	}
	return fmt.Sprintf("%spid=%d:start=%d:pst=%s:agent=%s", LockPrefix, pid, startUnix, hex.EncodeToString([]byte(pst)), agent)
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
		if !parseLockField(&info, part) {
			info.Managed = false // an unreadable pid names no holder: the lock is kept like a foreign one
		}
	}
	return info
}

// parseLockField fills one key=value field; false only for a pid that does not parse.
func parseLockField(info *LockInfo, part string) bool {
	k, v, ok := strings.Cut(part, "=")
	if !ok {
		return true
	}
	switch k {
	case "pid":
		n, err := strconv.Atoi(v)
		if err != nil {
			return false
		}
		info.PID = n
	case "pst":
		if b, err := hex.DecodeString(v); err == nil {
			info.PST = string(b)
		}
	case "start":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			info.StartUnix = n
		}
	case "agent":
		info.Agent = v
	}
	return true
}
