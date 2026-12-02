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
	restore()

	got := buf.String()
	if !strings.Contains(got, "shown 42\n") {
		t.Fatalf("verbose output = %q, want the Debugf line", got)
	}
	if Verbose() {
		t.Fatalf("restore() did not restore quiet mode")
	}
}
