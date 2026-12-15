package quality

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

const findingLimit = 6

// editedPaths returns all unique resolved file paths written by the tool call in order.
func editedPaths(in event.HookInput, root string) []string {
	raws := in.ToolPaths()
	if len(raws) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raws))
	out := make([]string, 0, len(raws))
	for _, raw := range raws {
		if resolved := resolveEditedPath(raw, in.CWD, root); resolved != "" && !seen[resolved] {
			seen[resolved] = true
			out = append(out, resolved)
		}
	}
	return out
}

// editedPath names the first file the session wrote, resolving symlinks before "..".
func editedPath(in event.HookInput, root string) string {
	return resolveEditedPath(in.ToolPath(), in.CWD, root)
}

func resolveEditedPath(file, cwd, root string) string {
	if file == "" {
		return ""
	}
	raw := file
	if !filepath.IsAbs(file) {
		base := cwd
		if base == "" {
			base = root
		} else if !filepath.IsAbs(base) {
			base = root + string(filepath.Separator) + base
		}
		raw = base + string(filepath.Separator) + file
	}
	if resolved, err := filepath.EvalSymlinks(raw); err == nil {
		return resolved
	}
	if cut := strings.LastIndex(raw, string(filepath.Separator)); cut > 0 {
		if dir, err := filepath.EvalSymlinks(raw[:cut]); err == nil && filepath.IsLocal(raw[cut+1:]) {
			return filepath.Join(dir, raw[cut+1:])
		}
	}
	if resolved, err := fsx.Canonical(raw); err == nil {
		return resolved
	}
	return filepath.Clean(raw)
}

// check reports plan filing for file and returns the path it now lives at: an archived plan has moved.
func (h *handler) check(file string) (string, string) {
	draft, err := fsx.Within(h.plans.Drafts, file)
	if err != nil {
		return fmt.Sprintf("Plan filing advisory: cannot locate edited file: %v; edit is unaffected.", err), file
	}
	if draft {
		return fmt.Sprintf("Plan draft saved under %q. For final filing, use YYYY-MM-DD-<slug>.md under %q "+
			"and add its README.md row (advisory only).", h.plans.Drafts, h.plans.Plans), file
	}
	inPlans, err := fsx.Within(h.plans.Plans, file)
	if err != nil {
		return fmt.Sprintf("Plan filing advisory: cannot locate plans directory: %v; edit is unaffected.", err), file
	}
	if !inPlans || filepath.Base(filepath.Dir(file)) == plan.ArchiveDirName {
		return "", file
	}
	var notes []string
	if filepath.Base(file) != "README.md" && filepath.Ext(file) == ".md" {
		if dest, archived, archErr := plan.ArchiveIfComplete(file); archErr != nil {
			notes = append(notes, fmt.Sprintf("Plan archive incomplete: %v", archErr))
		} else if archived {
			notes = append(notes, fmt.Sprintf("Plan archived (all tasks complete): %s", dest))
			file = dest
		}
	}
	findings, err := plan.CheckPlans(h.root, h.plans.Plans)
	if lint := planNote(findings, err); lint != "" {
		notes = append(notes, lint)
	}
	return strings.Join(notes, "\n"), file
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

// backlogShown caps the plans named at session start; the count line still covers all of them.
const backlogShown = 5

// backlog archives every completely ticked plan, then tells the session which active plans still hold open tasks.
func (h *handler) backlog(allow event.HookDecision) event.HookDecision {
	h.ensureConfig()
	if h.err != nil {
		return allow
	}
	var notes []string
	archived, err := plan.ArchiveCompleted(h.plans.Plans, false)
	if err != nil && len(archived) == 0 {
		return allow // no plans directory for this repository: nothing to report
	}
	for _, entry := range archived {
		notes = append(notes, "Plan archived (all tasks complete): "+entry.To)
		if cited := h.citing(filepath.Base(entry.From)); len(cited) > 0 {
			notes = append(notes, "It is still cited at its old path by "+strings.Join(cited, ", ")+
				"; repoint those to "+plan.ArchiveDirName+"/"+filepath.Base(entry.To)+".")
		}
	}
	rows, err := plan.Backlog(h.plans.Plans)
	if err != nil || len(rows) == 0 {
		return withNotes(allow, notes, "")
	}
	open := 0
	for _, row := range rows {
		open += row.Open
	}
	summary := fmt.Sprintf("plans: %d open tasks in %d active plans under %s", open, len(rows), h.plans.Plans)
	notes = append(notes, "Plan backlog (report-only): "+summary+". Oldest first:")
	for _, row := range rows[:min(backlogShown, len(rows))] {
		next := textx.Truncate(strings.TrimPrefix(strings.TrimPrefix(row.Next, "- [ ] "), "* [ ] "), 110)
		if row.Problem != "" {
			next += " (plan tick cannot read this plan: " + row.Problem + ")"
		}
		notes = append(notes, fmt.Sprintf("- %s: %d open, %d done; next: %s", filepath.Base(row.Path), row.Open, row.Done, next))
	}
	notes = append(notes, "A task whose work is in the tree is ticked with `claude-code plan tick <file> <id> --sha <commit>`; "+
		"one that no longer applies with `--strike <why>`; a plan with every task ticked is archived by this hook.")
	return withNotes(allow, notes, summary)
}

// withNotes gives the model the notes as context and the owner the one-line summary.
func withNotes(allow event.HookDecision, notes []string, summary string) event.HookDecision {
	if len(notes) == 0 {
		return allow
	}
	allow.Action, allow.AdditionalContext, allow.SystemMessage = event.ActionContext, strings.Join(notes, "\n"), summary
	return allow
}

// citing lists the root anchors, rules and reference docs that name a plan file; the plans directory repoints itself.
func (h *handler) citing(name string) []string {
	var out []string
	for _, pattern := range []string{"*.md", "rules/*.md", "docs/reference/*.md", "agents/*.md"} {
		files, err := filepath.Glob(filepath.Join(h.root, pattern))
		if err != nil {
			continue // a malformed pattern is a programming error; the note only loses that folder
		}
		for _, file := range files {
			if raw, err := os.ReadFile(file); err == nil && strings.Contains(string(raw), name) {
				if rel, err := filepath.Rel(h.root, file); err == nil {
					out = append(out, rel)
				}
			}
		}
	}
	return out
}
