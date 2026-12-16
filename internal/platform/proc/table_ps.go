//go:build !darwin

package proc

import (
	"context"
	"slices"
)

// Snapshot answers process lookups for one walk from a single ps table read, taken at the first lookup.
type Snapshot struct {
	ctx  context.Context
	rows map[int]Process
}

// NewSnapshot reads nothing until the first lookup, which ctx bounds.
func NewSnapshot(ctx context.Context) *Snapshot { return &Snapshot{ctx: ctx} }

// Process is pid's row; false when it is gone or the table cannot be read.
func (s *Snapshot) Process(pid int) (Process, bool) {
	p, ok := s.load()[pid]
	return p, ok
}

// Children are ppid's direct children in PID order.
func (s *Snapshot) Children(ppid int) []Process {
	var out []Process
	for _, p := range s.load() {
		if p.PPID == ppid {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b Process) int { return a.PID - b.PID })
	return out
}

func (s *Snapshot) load() map[int]Process {
	if s.rows != nil {
		return s.rows
	}
	rows, _ := Table(s.ctx)
	s.rows = make(map[int]Process, len(rows))
	for _, p := range rows {
		s.rows[p.PID] = p
	}
	return s.rows
}
