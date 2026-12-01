package diag

import (
	"bytes"
	"strings"
	"testing"

	_ "github.com/edotau/claude-code/internal/platform/nonet"
)

func TestDiagQuietByDefaultAndVerboseToggle(t *testing.T) {
	var buf bytes.Buffer
	defer SetOutput(&buf)()
	defer SetVerbose(false)()

	Debugf("hidden %s", "line")
	if buf.Len() != 0 {
		t.Fatalf("Debugf wrote in quiet mode: %q", buf.String())
	}
	restore := SetVerbose(true)
	Debugf("shown %d", 42)
	Logger().Debug("structured", "k", "v")
	restore()

	got := buf.String()
	if !strings.Contains(got, "shown 42\n") || !strings.Contains(got, "msg=structured k=v") {
		t.Fatalf("verbose output = %q, want both Debugf and slog debug lines", got)
	}
	if Verbose() {
		t.Fatalf("restore() did not restore quiet mode")
	}
}
