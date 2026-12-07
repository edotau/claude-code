package ansi_test

import (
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
