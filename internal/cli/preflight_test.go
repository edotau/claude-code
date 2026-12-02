package cli

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
)

func TestPreflightDiscoverRejectsConflictingFlags(t *testing.T) {
	vaulttest.Use(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"live", []string{"--live"}},
		{"refresh", []string{"--refresh"}},
		{"profile", []string{"--profile", "prod"}},
		{"live-profile", []string{"--live", "--profile", "prod"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--discover", "doctor-conflict-test-missing"}, tc.args...)
			code, stdout, stderr := hosttest.CaptureOutput(t, func() int { return cmdPreflight(args) })
			if code == 0 || !strings.Contains(stderr, "--discover cannot be combined with --live, --refresh or --profile") {
				t.Fatalf("code=%d stderr=%q, want discover conflict before discovery executes", code, stderr)
			}
			if stdout != "" {
				t.Fatalf("stdout=%q, want no execution output for conflicting flags", stdout)
			}
		})
	}
}
