package shell_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/platform/shell"
)

func BenchmarkQuote(b *testing.B) {
	b.Run("BarePath", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			shell.Quote("internal/platform/shell/quote.go")
		}
	})
	b.Run("Apostrophes", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			shell.Quote(`printf '%s\n' "$PWD"`)
		}
	})
}

func BenchmarkJoin(b *testing.B) {
	argv := []string{"git", "-C", "/work/my repo", "log", "--format=%h %s", "--", "author's notes.md"}
	b.ReportAllocs()
	for b.Loop() {
		shell.Join(argv)
	}
}

func BenchmarkSplitWords(b *testing.B) {
	const line = `git -C '/work/my repo' diff --stat -- internal/platform/shell/quote.go`
	b.ReportAllocs()
	for b.Loop() {
		if _, err := shell.SplitWords(line); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSplitSegments(b *testing.B) {
	const line = `git status --short | grep -v 'vendor/' > changes.txt && echo done`
	b.ReportAllocs()
	for b.Loop() {
		if _, err := shell.SplitSegments(line); err != nil {
			b.Fatal(err)
		}
	}
}
