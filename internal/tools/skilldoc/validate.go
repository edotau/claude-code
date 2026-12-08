package skilldoc

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	maxLines    = 150
	maxDescLen  = 1024
	maxNameLen  = 64
	skillSchema = 1
)

var inputTypes = map[string]bool{"string": true, "int": true, "bool": true, "path": true, "glob": true, "list": true}

// Validate returns decode problems, then frontmatter, stage (workflows only) and scenario findings.
func (d *Doc) Validate() []Finding {
	out := append([]Finding(nil), d.Problems...)
	v := validator{d: d, path: filepath.Join(d.Dir, "SKILL.md")}
	if d.Dir == "" {
		v.path = d.Name
	}
	v.front()
	if d.Kind == KindWorkflow {
		v.stages(d.Stages, nil)
	}
	v.path = filepath.Join(d.Dir, "scenarios.yaml")
	v.scenarios()
	return append(out, v.out...)
}

// check is one rule: bad says it is broken, msg says how.
type check struct {
	bad bool
	msg string
}

type validator struct {
	d    *Doc
	path string
	out  []Finding
}

func (v *validator) add(line int, rule string, lv Level, format string, a ...any) {
	v.out = append(v.out, Finding{Path: v.path, Line: line, Rule: rule, Level: lv, Msg: fmt.Sprintf(format, a...)})
}

// exists reports whether rel exists under the skill directory; with no directory (bytes parse) it is true.
func (v *validator) exists(rel string) bool {
	if v.d.Dir == "" {
		return true
	}
	_, err := os.Stat(filepath.Join(v.d.Dir, filepath.FromSlash(rel)))
	return err == nil
}

// front checks the frontmatter keys and the line cap.
func (v *validator) front() {
	f, d := v.d.Front, v.d
	v.nameRules(f.Name)
	v.descRules(f.Description)
	v.report(1, "frontmatter", LevelMedium, []check{
		{d.Kind == KindWorkflow && f.Schema != skillSchema, fmt.Sprintf("a workflow needs schema: %d", skillSchema)},
		{!f.Route.Valid(), "route holds an invalid selector"},
		{!oneOf(f.Parallel, "", "all", "fail_fast", "best_effort"), fmt.Sprintf("parallel %q is not all, fail_fast or best_effort", f.Parallel)},
	})
	v.report(1, "frontmatter", LevelLow, []check{
		{!oneOf(f.Metadata.Scope, "", "global", "harness"), "metadata.scope must be global or harness"},
	})
	for name, in := range f.Inputs {
		v.report(1, "frontmatter", LevelMedium, []check{{!inputTypes[in.Type], fmt.Sprintf("input %q has unknown type %q", name, in.Type)}})
	}
	v.loop()
	v.schedule()
	v.report(0, "max-lines", LevelLow, []check{{d.Lines > maxLines, fmt.Sprintf("%d lines without stage blocks, over %d", d.Lines, maxLines)}})
}

func (v *validator) schedule() {
	sc := v.d.Front.Schedule
	if sc.IsZero() {
		return
	}
	if sc.When == "" && len(sc.After) == 0 && sc.Cron == "" && len(sc.Events) == 0 && len(sc.Paths) == 0 {
		v.add(1, "schedule", LevelLow, "schedule is empty; set when, after, cron, events, or paths")
	}
	if sc.Cron != "" && len(strings.Fields(sc.Cron)) != 5 {
		v.add(1, "schedule", LevelMedium, "schedule.cron %q must be a 5-field cron expression", sc.Cron)
	}
	for _, field := range []struct {
		name string
		vals []string
	}{{"after", sc.After}, {"events", sc.Events}, {"paths", sc.Paths}} {
		for _, item := range field.vals {
			if strings.TrimSpace(item) == "" {
				v.add(1, "schedule", LevelLow, "schedule.%s contains an empty entry", field.name)
				break
			}
		}
	}
}

func (v *validator) loop() {
	lp := v.d.Front.Loop
	if lp.MaxIter == 0 && len(lp.Until) == 0 && strings.TrimSpace(lp.Unchanged) == "" {
		return
	}
	if lp.MaxIter < 0 {
		v.add(1, "loop", LevelMedium, "loop.max_iter %d must be >= 0", lp.MaxIter)
	}
	if (len(lp.Until) > 0 || strings.TrimSpace(lp.Unchanged) != "") && lp.MaxIter < 2 {
		v.add(1, "loop", LevelLow, "loop.until or loop.unchanged set while loop.max_iter (%d) < 2", lp.MaxIter)
	}
	stages := map[string]bool{}
	for _, st := range v.d.Stages {
		stages[st.Key] = true
	}
	for _, expr := range lp.Until {
		w, err := ParseWhen(expr)
		if err != nil {
			v.add(1, "loop", LevelHigh, "invalid loop.until %q: %v", expr, err)
			continue
		}
		for _, term := range w.Terms {
			v.checkLoopRef(term.Ref, stages, "loop.until")
		}
	}
	if u := strings.TrimSpace(lp.Unchanged); u != "" {
		segs := strings.Split(u, ".")
		if len(segs) < 2 || slices.Contains(segs, "") {
			v.add(1, "loop", LevelMedium, "loop.unchanged %q must be a dotted ref with non-empty segments", u)
		} else {
			v.checkLoopRef(segs, stages, "loop.unchanged")
		}
	}
}

func (v *validator) checkLoopRef(ref []string, stages map[string]bool, field string) {
	if len(ref) == 0 {
		return
	}
	if ref[0] == "inputs" {
		if field == "loop.until" && len(ref) >= 2 {
			if _, ok := v.d.Front.Inputs[ref[1]]; !ok && !loopInjectedInput(ref[1]) {
				v.add(1, "loop", LevelHigh, "%s references undeclared input %q", field, ref[1])
			}
		}
		return
	}
	if v.d.Kind == KindWorkflow && !stages[ref[0]] {
		v.add(1, "loop", LevelMedium, "%s references unknown stage %q", field, ref[0])
	}
}

func (v *validator) nameRules(name string) {
	v.report(1, "frontmatter", LevelMedium, []check{
		{name == "", "name is required"},
		{name != "" && (len(name) > maxNameLen || name != v.d.Name), fmt.Sprintf("name %q must equal the directory %q, at most %d chars", name, v.d.Name, maxNameLen)},
	})
}

func (v *validator) descRules(desc string) {
	low := strings.ToLower(desc)
	v.report(1, "frontmatter", LevelMedium, []check{{desc == "", "description is required"}})
	v.report(1, "frontmatter", LevelLow, []check{
		{len(desc) > maxDescLen, fmt.Sprintf("description is %d chars, over %d", len(desc), maxDescLen)},
		{desc != "" && !strings.Contains(low, "use for") && !strings.Contains(low, "use when"), `description should say "use for" or "use when"`},
	})
}

// report adds a finding for each broken check.
func (v *validator) report(line int, rule string, lv Level, checks []check) {
	for _, c := range checks {
		if c.bad {
			v.add(line, rule, lv, "%s", c.msg)
		}
	}
}

// scenarios checks scenarios.yaml against the document.
func (v *validator) scenarios() {
	sf := v.d.Scenarios
	if sf == nil {
		return
	}
	if sf.Skill != v.d.Name {
		v.add(0, "scenario", LevelMedium, "scenarios.yaml skill %q differs from %q", sf.Skill, v.d.Name)
	}
	seen := map[string]bool{}
	for _, sc := range sf.Scenarios {
		if !textx.ValidSlug(sc.ID) || seen[sc.ID] {
			v.add(0, "scenario", LevelMedium, "scenario_id %q is not a unique slug", sc.ID)
		}
		seen[sc.ID] = true
		v.scenario(sc)
	}
}

func (v *validator) scenario(sc Scenario) {
	v.report(0, "scenario", LevelMedium, []check{
		{!oneOf(sc.EvalType, "replay", "live", "chat"), fmt.Sprintf("scenario %q has unknown eval_type %q", sc.ID, sc.EvalType)},
		{sc.Fixture != "" && !v.exists(sc.Fixture), fmt.Sprintf("scenario %q fixture %q does not exist", sc.ID, sc.Fixture)},
	})
	if st := v.d.StageByRef(sc.Step); sc.Step != "" && st == nil {
		v.add(0, "scenario", LevelMedium, "scenario %q names unknown step %q", sc.ID, sc.Step)
	} else if st != nil {
		v.scenarioInput(sc, st)
	}
	all := sc.Assertions
	for _, t := range sc.Turns {
		all = append(all, t.Assertions...)
	}
	for i, a := range all {
		if msg := a.problem(); msg != "" {
			v.add(0, "scenario", LevelMedium, "scenario %q assertion %d: %s", sc.ID, i, msg)
		}
	}
}

// scenarioInput validates a scenario's input values against the step's input schema.
func (v *validator) scenarioInput(sc Scenario, st *Stage) {
	if sc.Input == nil || st.Input.IsZero() {
		return
	}
	schema, err := st.Input.Compile(v.d.Dir)
	if err != nil || schema == nil {
		return
	}
	rs, err := schema.Resolve(nil)
	if err != nil {
		return
	}
	if err := rs.Validate(sc.Input); err != nil {
		v.add(0, "scenario", LevelMedium, "scenario %q input fails the step input schema: %s", sc.ID, firstLine(err.Error()))
	}
}

// problem describes a malformed assertion, or returns "".
func (a Assertion) problem() string {
	switch a.Type {
	case AssertRequired, AssertForbidden:
		if _, err := regexp.Compile(a.Pattern); err != nil || a.Pattern == "" {
			return "pattern is empty or not RE2"
		}
	case AssertField:
		n := 0
		for _, set := range []bool{a.Equals != nil, a.Matches != "", a.MinItems != nil} {
			if set {
				n++
			}
		}
		if a.Path == "" || n != 1 {
			return "field needs path and exactly one of equals, matches, min_items"
		}
	case AssertSchema, AssertNotRun:
	default:
		return "unknown type " + a.Type
	}
	return ""
}

// loopInjectedInput reports inputs the workflow engine sets on every loop round, so docs never declare them.
func loopInjectedInput(name string) bool { return name == "iteration" || name == "prev" }
