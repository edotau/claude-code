package doctor_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/doctor"
)

func TestCABundleDrift(t *testing.T) {
	for _, k := range []string{"CLAUDE_CODE_CA_BUNDLE", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"} {
		t.Setenv(k, "") // the check reads all three; a machine with a corporate CA sets the last two
	}
	stateDir := t.TempDir()
	certsDir := filepath.Join(stateDir, "certs")
	if err := os.MkdirAll(certsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	drifted := filepath.Join(certsDir, "work-root.crt")
	if err := os.WriteFile(drifted, []byte("cert"), 0o644); err != nil {
		t.Fatal(err)
	}
	findings := doctor.CABundle(stateDir, nil).Run(context.Background())
	if len(findings) != 1 || findings[0].Status != doctor.StatusWarn || !strings.Contains(findings[0].FixCommand, "corp-ca-bundle.pem") {
		t.Fatalf("CABundle(drift) = %+v, want warn with mv fix", findings)
	}
	// Explicit vault CLAUDE_CODE_CA_BUNDLE silences filename drift warning.
	if got := doctor.CABundle(stateDir, map[string]string{"CLAUDE_CODE_CA_BUNDLE": drifted}).Run(context.Background()); len(got) != 0 {
		t.Fatalf("CABundle(vault override) = %+v, want empty", got)
	}
	// Renaming to corp-ca-bundle.pem turns it OK.
	if err := os.Rename(drifted, filepath.Join(certsDir, "corp-ca-bundle.pem")); err != nil {
		t.Fatal(err)
	}
	findings = doctor.CABundle(stateDir, nil).Run(context.Background())
	if len(findings) != 1 || findings[0].Status != doctor.StatusOK {
		t.Fatalf("CABundle(ok) = %+v, want ok", findings)
	}
}
