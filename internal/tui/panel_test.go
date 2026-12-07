package tui

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

func TestPanelRenderAndScreenNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	plain := ansi.Theme{Enabled: false, Palette: ansi.DefaultPalette()}

	empty := (Panel{}).Render(40, plain)
	if !strings.Contains(empty, "Panel") || !strings.Contains(empty, "(none)") {
		t.Fatalf("empty panel render = %q", empty)
	}
	p := Panel{
		Title:  "Status",
		Status: "ok",
		Rows:   []string{"   ", "row1\nline2\t" + strings.Repeat("a", 80)},
	}
	rendered := p.Render(40, plain)
	for line := range strings.SplitSeq(strings.TrimRight(rendered, "\n"), "\n") {
		if n := utf8.RuneCountInString(line); n > 40 {
			t.Errorf("panel line width %d > 40: %q", n, line)
		}
	}
	if n, err := p.WriteTo(nil); n != 0 || err != nil {
		t.Errorf("WriteTo(nil) = (%d, %v), want (0, nil)", n, err)
	}
	var buf bytes.Buffer
	if _, err := p.WriteTo(&buf); err != nil || buf.String() != p.String() {
		t.Errorf("WriteTo mismatch: err=%v", err)
	}

	buf.Reset()
	scr := NewScreen(&buf)
	if scr.ColorEnabled() {
		t.Error("Screen.ColorEnabled() = true with NO_COLOR=1")
	}
	_ = scr.EnterAltScreen()
	_ = scr.Clear()
	_ = scr.MoveCursor(2, 3)
	_ = scr.HideCursor()
	if buf.Len() != 0 {
		t.Errorf("no-color control escapes wrote %q, want empty", buf.String())
	}
}
