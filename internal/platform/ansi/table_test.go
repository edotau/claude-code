package ansi_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

func TestTableRender(t *testing.T) {
	if got := (ansi.Table{}).Render(); got != "" {
		t.Fatalf("empty Table.Render = %q, want empty", got)
	}
	tbl := ansi.Table{
		Columns:  []string{"ID", "Description"},
		Rows:     [][]string{{"abc", "a very long description\twith\nbreaks"}},
		MaxWidth: 20,
		Keep:     []int{0},
	}
	out := tbl.Render()
	var buf bytes.Buffer
	n, err := tbl.WriteTo(&buf)
	if err != nil || int(n) != len(out) || buf.String() != out {
		t.Fatalf("WriteTo = (%d, %v, %q), want %q", n, err, buf.String(), out)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("rendered %d lines, want 3:\n%s", len(lines), out)
	}
	for _, line := range lines {
		if strings.HasSuffix(line, " ") {
			t.Errorf("line has trailing space: %q", line)
		}
		if w := ansi.VisibleLen(line); w > tbl.MaxWidth {
			t.Errorf("line width %d exceeds MaxWidth %d: %q", w, tbl.MaxWidth, line)
		}
	}
	if !strings.HasPrefix(lines[2], "abc  ") || !strings.Contains(lines[2], "…") || strings.Contains(lines[2], "\t") {
		t.Fatalf("row 0 did not preserve kept col or flatten/truncate: %q", lines[2])
	}
}
