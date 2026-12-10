package plan

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// ReportSchema versions Report, the output of the plan.check builtin and of `plan check --format json`.
const ReportSchema = 1

// contextSection is the template section the first stage fills; Parse reads Decisions and Tasks by their lines.
const contextSection = "Context"

// Stage is where a draft stands in the plan workflow; Check derives it from the file alone, so it never drifts.
type Stage string

// Plan workflow stages, in order.
const (
	StageContext Stage = "context"
	StageDecide  Stage = "decide"
	StageTasks   Stage = "tasks"
	StageReady   Stage = "ready"
)

// Next says what the author does at s.
func (s Stage) Next() string {
	switch s {
	case StageContext:
		return "fill ## Context: goal, out of scope, target-shape rows with evidence, DECISION and Rejected lines"
	case StageDecide:
		return "approval stop 1: the owner answers each open decision (tick it, or strike it) before task detail"
	case StageTasks:
		return "write phases and task blocks, then clear every finding listed"
	}
	return "hand the draft back; it files under its dated name"
}

// Report is the deterministic verdict on one draft: its stage, what is open and each finding with its line.
type Report struct {
	Schema   int               `json:"schema"`
	Path     string            `json:"path"`
	ID       ids.PlanID        `json:"id"`
	Stage    Stage             `json:"stage"`
	Ready    bool              `json:"ready"`
	Next     string            `json:"next"`
	Tasks    int               `json:"tasks"`
	Open     []ids.GateKey     `json:"open_decisions"`
	Findings []analyze.Finding `json:"findings"`
}

type checker struct {
	shape    Shape
	path     string
	seen     map[string]bool
	context  bool
	findings []analyze.Finding
}

func (c *checker) add(line int, rule string, sev status.Severity, msg string) {
	c.findings = append(c.findings, analyze.Finding{File: c.path, Line: line, Rule: rule, Severity: sev, Message: msg})
}

// Check reads src once against the template's shape; it reports and never fails, a broken plan is a finding.
func Check(shape Shape, path string, src []byte) Report {
	raw := unix(string(src))
	c := &checker{shape: shape, path: path, seen: map[string]bool{}}
	c.front(raw)
	doc, err := Parse(path, src)
	if err != nil {
		c.add(1, "plan-parse", status.SeverityHigh, err.Error())
	}
	c.identity(doc)
	c.lines(raw)
	for _, name := range shape.Required {
		if !c.seen[name] {
			c.add(0, "plan-section", status.SeverityMedium, "missing section ## "+name)
		}
	}
	c.tasks(doc)
	slices.SortStableFunc(c.findings, func(a, b analyze.Finding) int { return cmp.Compare(a.Line, b.Line) })
	rep := Report{Schema: ReportSchema, Path: path, ID: doc.ID, Tasks: len(doc.Tasks), Open: openGates(doc),
		Findings: c.findings}
	switch {
	case c.context || !c.seen[contextSection]:
		rep.Stage = StageContext
	case len(rep.Open) > 0:
		rep.Stage = StageDecide
	case len(rep.Findings) > 0:
		rep.Stage = StageTasks
	default:
		rep.Stage = StageReady
	}
	rep.Ready, rep.Next = rep.Stage == StageReady, rep.Stage.Next()
	return rep
}

func (c *checker) front(raw string) {
	fm, _, has := textx.SplitFrontmatter(raw)
	keys := map[string]yaml.Node{}
	if !has || yaml.Unmarshal([]byte(fm), &keys) != nil {
		c.add(1, "plan-front", status.SeverityMedium, "no YAML frontmatter the template's keys can be read from")
		return
	}
	for _, key := range c.shape.Front {
		if _, ok := keys[key]; !ok {
			c.add(1, "plan-front", status.SeverityMedium, "frontmatter lacks "+key)
		}
	}
}

func (c *checker) identity(doc PlanDoc) {
	if !doc.ID.IsValid() {
		c.add(1, "plan-id", status.SeverityMedium, fmt.Sprintf("id %q is not YYYY-MM-DD-<slug>", doc.ID))
		return
	}
	if name := stem(c.path); name.IsValid() && name != doc.ID {
		c.add(1, "plan-id", status.SeverityMedium, fmt.Sprintf("id %q differs from the file name %q", doc.ID, name))
	}
}

// lines records the sections present and every template line left as the template wrote it.
func (c *checker) lines(raw string) {
	current := ""
	walk(strings.SplitSeq(raw, "\n"), func(n int, line string, fenced bool) {
		if name, _, ok := section(line, fenced); ok {
			current, c.seen[name] = name, true
		}
		trimmed := strings.TrimSpace(line)
		if _, left := c.shape.holders[trimmed]; !left {
			return
		}
		c.context = c.context || current == contextSection
		c.add(n+1, "plan-placeholder", status.SeverityMedium, "template placeholder left: "+textx.Truncate(trimmed, 60))
	})
}

func (c *checker) tasks(doc PlanDoc) {
	if len(doc.Tasks) == 0 {
		c.add(0, "plan-task", status.SeverityMedium, "no task lines; each is `- [ ] <id> — <title>` with a yaml block")
		return
	}
	byID := make(map[ids.OrderKey]Task, len(doc.Tasks))
	for _, t := range doc.Tasks {
		byID[t.ID] = t
	}
	for _, t := range doc.Tasks {
		if st := NormalizeStatus(t.Status); st != status.WorkPending && st != status.WorkRunning {
			continue
		}
		if !t.Manual && len(t.Owns) == 0 {
			c.add(t.Line, "plan-task", status.SeverityMedium, fmt.Sprintf("task %s has no owns, so it cannot be ticked", t.ID))
		}
		if !t.Manual && t.Verify == "" {
			c.add(t.Line, "plan-task", status.SeverityMedium, fmt.Sprintf("task %s has no verify command", t.ID))
		}
		for _, gate := range t.Gates {
			if _, ok := doc.Gates[gate]; !ok {
				c.add(t.Line, "plan-gate", status.SeverityMedium, fmt.Sprintf("task %s gates on %s, which no decision line declares", t.ID, gate))
			}
		}
		for _, dep := range Dependencies(t) {
			if d, ok := byID[dep]; ok && parked(d) {
				c.add(t.Line, "plan-after", status.SeverityMedium, fmt.Sprintf("task %s waits on %s, which is canceled, held or manual", t.ID, dep))
			}
		}
	}
}

// parked reports a task no dispatch will finish: canceled, held or manual, and not already done.
func parked(t Task) bool {
	st := NormalizeStatus(t.Status)
	return st != status.WorkPassed && (st == status.WorkCanceled || t.Hold != "" || t.Manual)
}

// openGates lists the unanswered decisions in number order, so two runs print the same line.
func openGates(doc PlanDoc) []ids.GateKey {
	open := []ids.GateKey{}
	for key, st := range doc.Gates {
		if st == status.GateOpen {
			open = append(open, key)
		}
	}
	slices.SortFunc(open, func(a, b ids.GateKey) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	})
	return open
}
