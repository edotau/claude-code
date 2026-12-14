package fsx_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

func BenchmarkWriteAtomic(b *testing.B) {
	data := bytes.Repeat([]byte("state record\n"), 256)
	for _, tc := range []struct {
		name  string
		write func(string, []byte, os.FileMode) error
	}{
		{"Sync", fsx.WriteAtomic},
		{"NoSync", fsx.WriteAtomicNoSync},
	} {
		b.Run(tc.name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "state")
			b.ReportAllocs()
			for b.Loop() {
				if err := tc.write(path, data, 0o600); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkAppendLine(b *testing.B) {
	path := filepath.Join(b.TempDir(), "events.jsonl")
	line := []byte(`{"event":"complete","elapsed_ms":42}`)
	b.ReportAllocs()
	for b.Loop() {
		if err := fsx.AppendLine(path, line, 0o600); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTail(b *testing.B) {
	path := filepath.Join(b.TempDir(), "transcript.jsonl")
	data := bytes.Repeat([]byte("{\"event\":\"complete\"}\n"), 16384)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		limit int64
	}{
		{"Whole", 1 << 20},
		{"Window", 256 << 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if fsx.Tail(path, tc.limit) == "" {
					b.Fatal("empty tail")
				}
			}
		})
	}
}
