package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// The README's menu image is the current menu: a verb added or reworded without `make generate` fails the gate.
func TestMenuSVGIsCurrent(t *testing.T) {
	got, err := os.ReadFile(filepath.Join("..", "..", menuSVGPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, menuSVG()) {
		t.Fatalf("%s is stale: run `make generate` and commit it", menuSVGPath)
	}
}

func captureUsage(t *testing.T) string {
	t.Helper()
	_, out, _ := hosttest.CaptureOutput(t, func() int { usage(os.Stdout); return 0 })
	return out
}

// Every usage line fits 80 columns (barring one unbreakable word); continuations start at the description column.
func TestUsageRowsWrapAtDescriptionColumn(t *testing.T) {
	out := captureUsage(t)
	const menuWidth = 80
	col := 2 + nameWidth
	for line := range strings.SplitSeq(out, "\n") {
		if utf8.RuneCountInString(line) > menuWidth && len(strings.Fields(line)) > 2 {
			t.Errorf("line over %d cols: %q", menuWidth, line)
		}
		if ind := len(line) - len(strings.TrimLeft(line, " ")); ind > 10 && ind != col {
			t.Errorf("continuation indent %d, want %d: %q", ind, col, line)
		}
	}
	for _, c := range commands() {
		if c.hidden {
			continue
		}
		if !regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(c.name) + ` +\S`).MatchString(out) {
			t.Errorf("row for %s missing or misaligned", c.name)
		}
	}
}
func BenchmarkUsage(b *testing.B) {
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	defer null.Close()
	b.ReportAllocs()
	for b.Loop() {
		if err := usage(null); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMenuRows(b *testing.B) {
	commands()
	b.ReportAllocs()
	for b.Loop() {
		menuRows()
	}
}
