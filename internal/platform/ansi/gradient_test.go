package ansi_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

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
