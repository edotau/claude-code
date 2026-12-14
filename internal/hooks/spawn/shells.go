package spawn

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// snapshotMark is in every command the host's Bash tool and Monitor run, and in no MCP server or host git process.
const snapshotMark = "/shell-snapshots/snapshot-"

// shellTableWait bounds the one ps read a Stop or SessionEnd makes.
const shellTableWait = 2 * time.Second

// toolShells are the host session's live background shells: its children running a snapshot shell in their own group.
func toolShells(ctx context.Context) []proc.Process {
	ctx, cancel := context.WithTimeout(ctx, shellTableWait)
	defer cancel()
	rows, err := proc.Table(ctx)
	if err != nil {
		return nil
	}
	byPID := make(map[int]proc.Process, len(rows))
	for _, p := range rows {
		byPID[p.PID] = p
	}
	host, ok := hostSession(byPID, os.Getpid())
	if !ok {
		return nil
	}
	var out []proc.Process
	for _, p := range rows {
		if p.PPID == host && p.PGID == p.PID && strings.Contains(p.Command, snapshotMark) {
			out = append(out, p)
		}
	}
	return out
}

// hostSession finds the claude process that ran this hook; a hook started from a tool shell (a probe) has none.
func hostSession(byPID map[int]proc.Process, self int) (int, bool) {
	p, ok := byPID[self]
	for hops := 0; ok && p.PID > 1 && hops < 32; hops++ {
		if p.PID != self && strings.Contains(p.Command, snapshotMark) {
			return 0, false
		}
		if p.PID != self && isHostCommand(p.Command) {
			return p.PID, true
		}
		p, ok = byPID[p.PPID]
	}
	return 0, false
}

func isHostCommand(cmd string) bool {
	exe, _, _ := strings.Cut(strings.TrimSpace(cmd), " ")
	return filepath.Base(exe) == "claude"
}

// shellLabel is the command a tool shell evaluates, without the snapshot preamble.
func shellLabel(cmd string) string {
	if _, rest, ok := strings.Cut(cmd, "eval '"); ok {
		if body, _, ok := strings.Cut(rest, "' < /dev/null"); ok {
			cmd = body
		}
	}
	return textx.Truncate(strings.Join(strings.Fields(cmd), " "), 100)
}

// shellReport lists the live shells at a turn's end so finished ones get stopped and live watches kept on purpose.
func shellReport(shells []proc.Process) string {
	if len(shells) == 0 {
		return ""
	}
	lines := []string{fmt.Sprintf("%d background shell(s) from this session are still running; stop finished ones "+
		"(TaskStop), keep live watches; any left are stopped when the session ends:", len(shells))}
	for _, p := range shells {
		lines = append(lines, fmt.Sprintf("- pid %d, up %s: %s", p.PID, p.Elapsed, shellLabel(p.Command)))
	}
	return strings.Join(lines, "\n")
}

// reapShells sends SIGTERM to each shell's process group when the session ends, so none outlive it.
func reapShells(shells []proc.Process, logger *slog.Logger) {
	for _, p := range shells {
		process, err := os.FindProcess(p.PID)
		if err == nil {
			err = proc.SignalGroup(process, false)
		}
		logger.Info("spawn: session end stopped a background shell", "pid", p.PID, "cmd", shellLabel(p.Command), "err", err)
	}
}
