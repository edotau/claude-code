package proc_test

import (
	"os"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// BenchmarkProcessWalk is the Stop and SessionEnd ancestry walk: this process up to init, one lookup per hop.
func BenchmarkProcessWalk(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		procs := proc.NewSnapshot(b.Context())
		p, ok := procs.Process(os.Getpid())
		for ok && p.PID > 1 {
			p, ok = procs.Process(p.PPID)
		}
	}
}

// BenchmarkProcessChildren is the spawn module's child list of the host session.
func BenchmarkProcessChildren(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		proc.NewSnapshot(b.Context()).Children(os.Getppid())
	}
}

// BenchmarkTable is the full ps read the walk and child list replace on darwin.
func BenchmarkTable(b *testing.B) {
	for b.Loop() {
		if _, err := proc.Table(b.Context()); err != nil {
			b.Skip("no ps:", err)
		}
	}
}
