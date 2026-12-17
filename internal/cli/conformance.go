package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/driver/codex"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/ops/install"
)

// checkAgentSetup composes the existing projections with local entry-point and declared-capability inspection.
func checkAgentSetup(ctx context.Context) []doctor.Finding {
	root, binDir, err := installedHome()
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusWarn, Summary: "agent setup not checked", Detail: err.Error()}}
	}
	steps := install.SyncAgentHarnessWith(root, binDir, "", "all", true)
	steps = append(steps, install.SyncAgentHooks(ctx, install.Options{
		Root: root, BinDir: binDir, AgentHooks: agentHookFiles(),
	}, true)...)
	out := setupProjectionFindings(steps)
	for _, s := range install.InspectAgentSetup(root, binDir) {
		f := setupFinding(s)
		if s.Status == install.Skipped {
			f.Status = doctor.StatusSkip
			f.FixCommand = ""
		}
		out = append(out, f)
	}
	out = append(out, doctor.HookWiring(filepath.Join(root, "settings.json"), doctor.UserHome()).Run(ctx)...)
	out = append(out, setupCapabilities()...)
	return append(out, doctor.Finding{Status: doctor.StatusSkip, Summary: "external host selections and running sessions",
		Detail: "Inspects this process's PATH and local generated files. T3/IDE binary selections, host-specific environment, " +
			"already running processes, remote/WSL setup and model inference require separate checks."})
}

func setupProjectionFindings(steps []install.Step) []doctor.Finding {
	var out []doctor.Finding
	current := 0
	for _, s := range steps {
		if s.Status == install.Unchanged {
			current++
			continue
		}
		out = append(out, setupFinding(s))
	}
	return append(out, doctor.Finding{Status: doctor.StatusOK,
		Summary: fmt.Sprintf("%d generated instruction, MCP, hook and launcher targets current", current)})
}

func setupFinding(s install.Step) doctor.Finding {
	f := doctor.Finding{Status: doctor.StatusOK, Summary: s.Name, Detail: s.Path}
	if s.Reason != "" {
		f.Detail = s.Reason
		if s.Path != "" {
			f.Detail = s.Path + ": " + s.Reason
		}
	}
	if s.Status != install.Unchanged {
		f.Status = doctor.StatusWarn
		f.FixCommand = "claude-code agents sync --dry-run; see docs/reference/setup.md"
	}
	return f
}

func setupCapabilities() []doctor.Finding {
	drivers := []subagents.Driver{&claude.Driver{}, &codex.Driver{}, &copilot.Driver{}, &gemini.Driver{}, &opencode.Driver{}}
	var out []doctor.Finding
	for _, d := range drivers {
		out = append(out, setupDriverCapabilities(string(d.Agent()), d))
	}
	out = append(out, setupDriverCapabilities("pi runner", &pi.Driver{}))
	return append(out, doctor.Finding{Status: doctor.StatusOK, Summary: "qwen: launch-only capability",
		Detail: "Magnitude host launch with instructions and MCP projection; no dispatch driver or native hook projection."})
}

func setupDriverCapabilities(name string, d subagents.Driver) doctor.Finding {
	runners := make([]string, 0, len(d.Runners()))
	for _, runner := range d.Runners() {
		runners = append(runners, string(runner))
	}
	abilities := []string{"no native ability switches declared"}
	if rows := d.Abilities(); len(rows) > 0 {
		abilities = nil
		for _, row := range rows {
			abilities = append(abilities, fmt.Sprintf("%s via %s (runners=%v, verified=%t, direct-only=%t)",
				row.Ability, row.Switch.Kind, row.Runners, row.Verified, row.DirectOnly))
		}
	}
	return doctor.Finding{Status: doctor.StatusOK, Summary: name + ": declared capabilities",
		Detail: "runners=" + strings.Join(runners, ",") + "; " + strings.Join(abilities, "; ")}
}
