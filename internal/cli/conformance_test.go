package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/ops/install"
)

func TestAgentSetupReportsMissingAndBrokenSharedSkills(t *testing.T) {
	home := bootstrapCLIHome(t)
	root := filepath.Join(home, ".claude")
	skill := filepath.Join(root, "skills", "fixture")
	if err := os.MkdirAll(skill, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("# Fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	links, err := install.SkillLinks(root)
	if err != nil || len(links) != 1 {
		t.Fatalf("skill discovery: %v %v", links, err)
	}
	for _, state := range []string{"missing", "healthy", "broken"} {
		if state == "healthy" {
			install.ApplyLinks(t.Context(), root, links, false)
		} else if state == "broken" {
			if err := os.Remove(links[0].Path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(home, "absent"), links[0].Path); err != nil {
				t.Fatal(err)
			}
		}
		found := false
		for _, f := range checkAgentSetup(t.Context()) {
			if f.Summary == "skill fixture" {
				found = true
				if (f.Status == doctor.StatusOK) != (state == "healthy") {
					t.Fatalf("%s skill status: %+v", state, f)
				}
			}
		}
		if !found {
			t.Fatalf("%s shared skill projection was not inspected", state)
		}
	}
}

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
