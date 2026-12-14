package textx_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/platform/textx"
)

func BenchmarkFormatByteCount(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"Bytes", 512},
		{"Negative", -123},
		{"Single", 1},
		{"KiB", 1536},
		{"MiB", 2 * 1024 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				textx.FormatByteCount(tc.size)
			}
		})
	}
}
