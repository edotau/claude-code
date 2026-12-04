package ansi_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

func TestStripAndStyle(t *testing.T) {
	st := ansi.Style("1;32")
	if got := st.Paint("ok", false); got != "ok" {
		t.Fatalf("Paint disabled = %q, want %q", got, "ok")
	}
	if got := ansi.Style("").Paint("ok", true); got != "ok" {
		t.Fatalf("empty Style.Paint = %q, want %q", got, "ok")
	}
	painted := st.Paint("ok", true)
	if painted != "\x1b[1;32mok\x1b[0m" {
		t.Fatalf("Paint enabled = %q", painted)
	}
	// Strip removes CSI, OSC (BEL and ST), two-byte ESC and unterminated sequences while keeping UTF-8.
	seq := painted + " \x1b]0;title\x07\x1b]8;;https://example.test\x1b\\café\x1bM\x1b[38"
	if got := ansi.Strip(seq); got != "ok café" {
		t.Fatalf("Strip = %q, want %q", got, "ok café")
	}
	if got := ansi.VisibleLen(seq); got != 7 {
		t.Fatalf("VisibleLen = %d, want 7", got)
	}
}

func TestColorPolicyAndGradient(t *testing.T) {
	var buf bytes.Buffer
	for _, k := range []string{"NO_COLOR", "CLICOLOR_FORCE", "FORCE_COLOR", "COLORTERM"} {
		t.Setenv(k, "")
	}
	t.Setenv("TERM", "xterm")
	if ansi.ColorEnabled(&buf) {
		t.Fatal("ColorEnabled(non-TTY) = true, want false")
	}
	t.Setenv("FORCE_COLOR", "1")
	if !ansi.ColorEnabled(&buf) {
		t.Fatal("FORCE_COLOR=1 should enable colour on non-TTY")
	}
	t.Setenv("NO_COLOR", "1")
	if ansi.ColorEnabled(&buf) {
		t.Fatal("NO_COLOR must override FORCE_COLOR")
	}
	if ansi.DetectDepth() != ansi.DepthBasic {
		t.Fatalf("DetectDepth basic = %v, want DepthBasic", ansi.DetectDepth())
	}
	t.Setenv("TERM", "xterm-256color")
	if ansi.DetectDepth() != ansi.Depth256 {
		t.Fatalf("DetectDepth 256 = %v, want Depth256", ansi.DetectDepth())
	}
	t.Setenv("COLORTERM", "truecolor")
	if ansi.DetectDepth() != ansi.DepthTrue {
		t.Fatalf("DetectDepth true = %v, want DepthTrue", ansi.DetectDepth())
	}

	names := ansi.GradientNames()
	stops, ok := ansi.GradientStops(ansi.DefaultGradient)
	if len(names) == 0 || !slices.IsSorted(names) || !ok || len(stops) < 2 {
		t.Fatalf("gradients invalid: names=%v stops=%v ok=%v", names, stops, ok)
	}
	if _, ok := ansi.GradientStops("does-not-exist"); ok {
		t.Fatal("unknown gradient unexpectedly resolved")
	}
	if ansi.GradAt(stops, -1) != stops[0] || ansi.GradAt(stops, 2) != stops[len(stops)-1] || ansi.GradAt(nil, 0.5) != (ansi.RGB{}) {
		t.Fatal("GradAt boundary invariants failed")
	}
	theme := ansi.Theme{Enabled: true, Palette: ansi.DefaultPalette(), Stops: stops, Depth: ansi.DepthTrue}
	help := "Usage: tool [flags]\n\nFLAGS\n  --dry-run  preview changes\n      details here"
	if ansi.Strip(theme.Sweep("hello world")) != "hello world" || ansi.Strip(theme.Help(help)) != help {
		t.Fatal("Strip(Sweep/Help) altered visible text")
	}
}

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
