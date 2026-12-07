package quality

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/flow/plan"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

const findingLimit = 6

func editedPath(in event.HookInput, root string) string {
	file := in.ToolPath()
	if file == "" {
		return ""
	}
	if filepath.IsAbs(file) {
		return filepath.Clean(file)
	}
	cwd := in.CWD
	if cwd == "" {
		cwd = root
	} else if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(root, cwd)
	}
	return filepath.Join(cwd, file)
}

func (h *handler) check(file string) string {
	draft, err := fsx.Within(h.plans.Drafts, file)
	if err != nil {
		return fmt.Sprintf("Plan filing advisory: cannot locate edited file: %v; edit is unaffected.", err)
	}
	if draft {
		return fmt.Sprintf("Plan draft saved under %q. For final filing, use YYYY-MM-DD-<slug>.md under %q "+
			"and add its README.md row (advisory only).", h.plans.Drafts, h.plans.Plans)
	}
	inPlans, err := fsx.Within(h.plans.Plans, file)
	if err != nil {
		return fmt.Sprintf("Plan filing advisory: cannot locate plans directory: %v; edit is unaffected.", err)
	}
	if !inPlans {
		return ""
	}
	if filepath.Base(filepath.Dir(file)) == plan.ArchiveDirName {
		return ""
	}
	var notes []string
	if filepath.Base(file) != "README.md" && filepath.Ext(file) == ".md" {
		if dest, archived, archErr := plan.ArchiveIfComplete(file); archErr != nil {
			notes = append(notes, fmt.Sprintf("Plan archive incomplete: %v", archErr))
		} else if archived {
			notes = append(notes, fmt.Sprintf("Plan archived (all tasks complete): %s", dest))
		}
	}
	findings, err := analyze.CheckPlans(h.root, h.plans.Plans)
	if lint := planNote(findings, err); lint != "" {
		notes = append(notes, lint)
	}
	return strings.Join(notes, "\n")
}

func planNote(findings []analyze.Finding, checkErr error) string {
	var notes []string
	total := 0
	for _, finding := range findings {
		if !strings.HasPrefix(finding.Rule, "plan-name") && !strings.HasPrefix(finding.Rule, "plan-index-") {
			continue
		}
		total++
		if len(notes) < findingLimit {
			notes = append(notes, fmt.Sprintf("%s [%s]: %s", finding.File, finding.Rule, finding.Message))
		}
	}
	if total > len(notes) {
		notes = append(notes, fmt.Sprintf("%d more filing findings not shown.", total-len(notes)))
	}
	if checkErr != nil {
		notes = append(notes, fmt.Sprintf("Plan check incomplete: %v", checkErr))
	}
	if len(notes) == 0 {
		return ""
	}
	return "Plan filing advisory (report-only; edit is unaffected):\n" + strings.Join(notes, "\n")
}
