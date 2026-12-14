package remember

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// sharedHostIdle is how long a session on a shared host (agy's language server, opencode serve) may go without a
// prompt or a stop before its lease lapses: the host process outlives every session it serves.
const sharedHostIdle = 2 * time.Hour

// shells are the wrappers a CLI may run a hook command through; the lease skips them to the CLI process.
var shells = []string{"sh", "bash", "zsh", "dash", "fish"}

// sharedHost reports an agent whose hooks run under one process that serves many sessions.
func sharedHost(agent route.AgentID) bool {
	return agent == route.AgentGemini || agent == route.AgentOpencode
}

// hostPID is the process whose life holds this session's lease: the hook's parent, or past it any shell wrapper up to
// the CLI that ran it. A process table that cannot be read leaves the parent.
func hostPID() int {
	pid := os.Getppid()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rows, err := proc.Table(ctx)
	if err != nil {
		return pid
	}
	byPID := make(map[int]proc.Process, len(rows))
	for _, r := range rows {
		byPID[r.PID] = r
	}
	for range 8 {
		row, ok := byPID[pid]
		if !ok || row.PPID <= 1 || !slices.Contains(shells, commandName(row.Command)) {
			return pid
		}
		pid = row.PPID
	}
	return pid
}

// commandName is the base name of a command line's program, without a login shell's leading dash.
func commandName(command string) string {
	name := command
	for i, c := range command {
		if c == ' ' || c == '\t' {
			name = command[:i]
			break
		}
	}
	base := filepath.Base(name)
	if len(base) > 1 && base[0] == '-' {
		base = base[1:]
	}
	return base
}

// loadAlive reports a load's lease still held: its host process runs and, on a shared host, its session was active
// within sharedHostIdle.
func (h *handler) loadAlive(l memo.HandoffLoad) bool {
	if !proc.Alive(l.PID, l.Start) {
		return false
	}
	return !sharedHost(l.Agent) || h.sessionActive(l.Session)
}

// seenFile is the stamp a shared-host session touches at each prompt and stop.
func (h *handler) leaseSeenFile(session string) string {
	return h.memState(filepath.Join("handoff-seen", safeName(session)))
}

// sessionActive reports a stamp touched within sharedHostIdle.
func (h *handler) sessionActive(session string) bool {
	info, err := os.Stat(h.leaseSeenFile(session))
	return err == nil && h.opts.Now().Sub(info.ModTime()) < sharedHostIdle
}

// touchSeen stamps a shared-host session's activity; other agents' leases end with their process, so they write none.
func (h *handler) touchSeen(session string) {
	if session == "" || !sharedHost(h.sessionAgent()) {
		return
	}
	path := h.leaseSeenFile(session)
	now := h.opts.Now()
	if err := os.Chtimes(path, now, now); err == nil {
		return
	}
	_ = fsx.WriteAtomic(path, nil, 0o600)
}
