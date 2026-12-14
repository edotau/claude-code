package ansi_test

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

func BenchmarkStrip(b *testing.B) {
	for _, tc := range []struct{ name, text string }{
		{"Plain", strings.Repeat("worker completed request successfully. ", 32)},
		{"Styled", strings.Repeat("\x1b[32mworker completed café 日本語\x1b[0m ", 32)},
		{"Short", "\x1b[32mok\x1b[0m"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ansi.Strip(tc.text)
			}
		})
	}
}

func BenchmarkTableRender(b *testing.B) {
	table := ansi.Table{Columns: []string{"Worker", "State", "Detail"}, MaxWidth: 80}
	for range 16 {
		table.Rows = append(table.Rows, []string{"worker-1", "\x1b[32mready\x1b[0m", "completed café 日本語"})
	}
	b.ReportAllocs()
	for b.Loop() {
		table.Render()
	}
}
