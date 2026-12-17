package cli

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/ops/install"
)

func TestSetupProjectionPreservedForeignFilesWarn(t *testing.T) {
	for _, state := range []install.Status{install.Keep, install.Kept, install.Skipped, install.Failed, install.Install, install.Replace} {
		out := setupProjectionFindings([]install.Step{{Name: "codex-host", Path: "/host/codex", Status: state}})
		if len(out) != 2 || out[0].Status != doctor.StatusWarn || out[0].FixCommand == "" {
			t.Fatalf("%s is silently healthy: %+v", state, out)
		}
	}
}

func TestSetupCapabilitiesPreservesVendorDifferences(t *testing.T) {
	rows := setupCapabilities()
	wants := map[string]string{
		"codex: declared capabilities":     "verified=false",
		"copilot: declared capabilities":   "runners=sdk,cli",
		"gemini: declared capabilities":    "no native ability switches declared",
		"pi runner: declared capabilities": "runners=pi",
		"qwen: launch-only capability":     "no dispatch driver or native hook projection",
		"claude: declared capabilities":    "direct-only=true",
		"opencode: declared capabilities":  "runners=serve,cli",
	}
	for _, row := range rows {
		want, ok := wants[row.Summary]
		if !ok || !strings.Contains(row.Detail, want) {
			t.Fatalf("unexpected declaration: %+v", row)
		}
		delete(wants, row.Summary)
	}
	if len(wants) > 0 {
		t.Fatalf("missing declarations: %v", wants)
	}
}
