package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type lifecycleReport struct {
	Path     string             `json:"path"`
	Phases   []skilldoc.Phase   `json:"phases"`
	Findings []skilldoc.Finding `json:"findings"` // informational; inspect still exits 0
}

// runLifecycleInspect prints a lifecycle file as a phase table with its findings; findings keep exit 0.
func runLifecycleInspect(gb GraphBackend, path, format string, streams IO) int {
	root := resolveRepoRoot("")
	if path == "" {
		path = filepath.Join(root, "skills", "lifecycle.yaml")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return failRuntime(streams, "workflow inspect", err)
	}
	l, err := skilldoc.ParseLifecycle(raw)
	if err != nil {
		return failRuntime(streams, "workflow inspect", err)
	}
	app := DefaultApp(gb)
	rep := lifecycleReport{Path: path, Phases: l.Phases, Findings: l.Validate(path, skilldoc.KnownWorkflow(root, app.hasVerbPath))}
	if format == "json" {
		return writeJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "%s (%d phases)\n", l.Name, len(l.Phases))
	fmt.Fprintf(streams.Out, "  %-12s %-32s %-26s %s\n", "KEY", "WORKFLOW", "CONSUMES", "PRODUCES")
	for _, p := range l.Phases {
		key := p.Key
		if p.Optional {
			key += "?"
		}
		fmt.Fprintf(streams.Out, "  %-12s %-32s %-26s %s\n", key, p.Workflow, kindList(p.Consumes), kindList(p.Produces))
	}
	fmt.Fprintf(streams.Out, "%d findings\n", len(rep.Findings))
	for _, f := range rep.Findings {
		fmt.Fprintf(streams.Out, "%s %s: %s\n", f.Level, f.Rule, f.Msg)
	}
	return ExitOK
}

func kindList(kinds []string) string {
	if len(kinds) == 0 {
		return "-"
	}
	return strings.Join(kinds, ",")
}

// hasVerbPath reports whether words ("claude-code worktree land") name a registered verb and subcommand.
func (a *App) hasVerbPath(words []string) bool {
	if len(words) < 2 || words[0] != "claude-code" || len(words) > 3 {
		return false
	}
	v, ok := a.byName[words[1]]
	if !ok {
		return false
	}
	if len(words) == 2 {
		return true
	}
	if v.spec == nil {
		return false
	}
	_, ok = v.spec().find(words[2])
	return ok
}
