package menu

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRenderRespectsWidthAndWrite(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	if got := Render(nil, 80, false); got != "" {
		t.Fatalf("Render(nil) = %q, want empty", got)
	}
	items := []Item{
		{Group: "OPS", Command: "doctor", Summary: "line1\nline2\t" + strings.Repeat("x", 120)},
	}
	for _, width := range []int{32, 200} {
		limit := min(width, MaxWidth)
		rendered := Render(items, width, false)
		for line := range strings.SplitSeq(strings.TrimRight(rendered, "\n"), "\n") {
			if n := utf8.RuneCountInString(line); n > limit {
				t.Errorf("width=%d: line len %d exceeds %d: %q", width, n, limit, line)
			}
		}
	}
	if err := Write(nil, items, 80); err != nil {
		t.Errorf("Write(nil) error = %v", err)
	}
	var buf bytes.Buffer
	if err := Write(&buf, items, 60); err != nil || !strings.Contains(buf.String(), "doctor") {
		t.Errorf("Write() err=%v out=%q", err, buf.String())
	}
}
