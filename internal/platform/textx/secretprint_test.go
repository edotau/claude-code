package textx_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/textx"
)

func TestPrintSecretsRedactsNonTTY(t *testing.T) {
	var buf bytes.Buffer
	secret := "s3cr3tval"
	if err := textx.PrintSecrets(&buf, "token", secret); err != nil {
		t.Fatalf("PrintSecrets: %v", err)
	}
	if got := buf.String(); got != "token: [redacted: 9 bytes]\n" || strings.Contains(got, secret) {
		t.Fatalf("PrintSecrets(labeled) = %q", got)
	}
	buf.Reset()
	if err := textx.PrintSecrets(&buf, "", "x"); err != nil {
		t.Fatalf("PrintSecrets(unlabeled): %v", err)
	}
	if got := buf.String(); got != "[redacted: 1 byte]\n" {
		t.Fatalf("PrintSecrets(unlabeled) = %q", got)
	}
}
