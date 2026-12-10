package redact_test

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/redact"
)

func makeCleanLines(size int) []byte {
	const line = "2026-12-10T00:00:00Z INFO worker completed request status=200 duration_ms=12 path=/internal/pkg/service.go\n"
	return []byte(strings.Repeat(line, (size+len(line)-1)/len(line))[:size])
}

func BenchmarkScrubberBytesClean32K(b *testing.B) {
	s := redact.NewScrubber(longSecret, otherSecret)
	in := makeCleanLines(32 * 1024)
	b.SetBytes(int64(len(in)))
	b.ReportAllocs()
	for b.Loop() {
		out := s.Bytes(in)
		if len(out) != len(in) {
			b.Fatalf("len = %d, want %d", len(out), len(in))
		}
	}
}

func BenchmarkScrubberBytesMatch4K(b *testing.B) {
	s := redact.NewScrubber(longSecret, otherSecret)
	in := makeCleanLines(4096)
	in = append(in[:1200], append([]byte(" token=ghp_0123456789abcdef secret="+longSecret+" "), in[1200:]...)...)
	b.SetBytes(int64(len(in)))
	b.ReportAllocs()
	for b.Loop() {
		out := s.Bytes(in)
		if !bytes.Contains(out, []byte("[REDACTED]")) {
			b.Fatal("expected redacted output")
		}
	}
}

func BenchmarkMaskingWriterClean32K(b *testing.B) {
	s := redact.NewScrubber(longSecret, otherSecret)
	chunk := makeCleanLines(4096)
	b.SetBytes(int64(8 * len(chunk)))
	b.ReportAllocs()
	for b.Loop() {
		w := redact.NewMaskingWriter(io.Discard, s)
		for range 8 {
			if _, err := w.Write(chunk); err != nil {
				b.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			b.Fatal(err)
		}
	}
}
