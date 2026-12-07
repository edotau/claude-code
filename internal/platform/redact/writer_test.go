package redact_test

import (
	"bytes"
	"testing"

	"github.com/edotau/claude-code/internal/platform/redact"
)

func TestMaskingWriterMasksSecretSplitAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := redact.NewMaskingWriter(&out, redact.NewScrubber(longSecret))

	split := len(shortPrefix) + 3
	chunks := []string{"first line\nvalue " + longSecret[:split], longSecret[split:] + " end\n"}
	for _, chunk := range chunks {
		if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(chunk))
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got, want := out.String(), "first line\nvalue [REDACTED] end\n"; got != want {
		t.Fatalf("output = %q; want %q", got, want)
	}
}
