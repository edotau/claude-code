package skilldoc

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/status"
)

// ScenarioFile is skills/<name>/scenarios.yaml.
type ScenarioFile struct {
	Schema      int        `yaml:"schema"`
	Skill       string     `yaml:"skill"`
	Description string     `yaml:"description"`
	Scenarios   []Scenario `yaml:"scenarios"`
}

// Scenario is one case; Step is empty for the whole workflow.
type Scenario struct {
	ID           string         `yaml:"scenario_id"`
	Description  string         `yaml:"description"`
	EvalType     string         `yaml:"eval_type"` // replay | live | chat
	Step         string         `yaml:"step"`
	Input        map[string]any `yaml:"input"`
	Fixture      string         `yaml:"fixture"`
	SystemPrompt map[string]any `yaml:"system_prompt"`
	Turns        []Turn         `yaml:"turns"`
	Assertions   []Assertion    `yaml:"assertions"`
}

// Turn is one chat-style exchange.
type Turn struct {
	UserInput  string      `yaml:"user_input"`
	Assertions []Assertion `yaml:"assertions"`
}

// Assertion types.
const (
	AssertRequired  = "required_pattern"
	AssertForbidden = "forbidden_pattern"
	AssertSchema    = "schema_valid"
	AssertField     = "field"
	AssertNotRun    = "not_run"
)

// Assertion is one check; which keys apply depends on Type.
type Assertion struct {
	Type     string `yaml:"type"`
	Pattern  string `yaml:"pattern"`
	Message  string `yaml:"message"`
	Path     string `yaml:"path"`
	Equals   any    `yaml:"equals"`
	Matches  string `yaml:"matches"`
	MinItems *int   `yaml:"min_items"`
	Step     string `yaml:"step"`
}

// ParseScenarios decodes scenarios.yaml strictly.
func ParseScenarios(src []byte) (*ScenarioFile, error) {
	var sf ScenarioFile
	dec := yaml.NewDecoder(bytes.NewReader(src))
	dec.KnownFields(true)
	if err := dec.Decode(&sf); err != nil {
		return nil, fmt.Errorf("skilldoc: scenarios: %s", firstLine(err.Error()))
	}
	return &sf, nil
}

// StepResult is what a step produced: reply text, decoded typed output, its schema and not-run steps.
type StepResult struct {
	Reply  string
	Output any
	Schema *jsonschema.Schema
	NotRun map[string]bool
}

// AssertionResult is the verdict of one assertion.
type AssertionResult struct {
	Index   int
	Type    string
	Verdict status.Verdict
	Message string
}

// ScenarioResult is the verdict of one scenario: fail beats not_run beats pass.
type ScenarioResult struct {
	ID         string
	Verdict    status.Verdict
	Assertions []AssertionResult
}

// Run evaluates the scenario's assertions against res. A not-run step is never a pass.
func (sc Scenario) Run(res StepResult) ScenarioResult {
	out := ScenarioResult{ID: sc.ID, Verdict: status.VerdictPass}
	for i, a := range sc.Assertions {
		r := a.eval(i, sc.Step, res)
		out.Assertions = append(out.Assertions, r)
		switch {
		case r.Verdict == status.VerdictFail:
			out.Verdict = status.VerdictFail
		case r.Verdict == status.VerdictNotRun && out.Verdict == status.VerdictPass:
			out.Verdict = status.VerdictNotRun
		}
	}
	return out
}

func (a Assertion) eval(i int, step string, res StepResult) AssertionResult {
	r := AssertionResult{Index: i, Type: a.Type, Verdict: status.VerdictFail}
	if a.Step != "" {
		step = a.Step
	}
	if a.Type == AssertNotRun {
		r.Verdict = verdictOf(res.NotRun[step])
		r.Message = pick(a.Message, "step "+step+" recorded as not run")
		return r
	}
	if res.NotRun[step] {
		r.Verdict, r.Message = status.VerdictNotRun, "step "+step+" did not run"
		return r
	}
	ok, why := a.holds(res)
	r.Verdict, r.Message = verdictOf(ok), why
	if !ok && a.Message != "" {
		r.Message = a.Message + ": " + why
	}
	return r
}

func verdictOf(ok bool) status.Verdict {
	if ok {
		return status.VerdictPass
	}
	return status.VerdictFail
}

func pick(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// holds checks one non-not_run assertion and explains a failure.
func (a Assertion) holds(res StepResult) (bool, string) {
	switch a.Type {
	case AssertRequired, AssertForbidden:
		re, err := regexp.Compile(a.Pattern)
		if err != nil {
			return false, "bad pattern: " + err.Error()
		}
		matched := re.MatchString(res.Reply)
		return matched == (a.Type == AssertRequired), fmt.Sprintf("%s %q matched=%v", a.Type, a.Pattern, matched)
	case AssertSchema:
		return schemaHolds(res)
	case AssertField:
		return a.fieldHolds(res.Output)
	}
	return false, "unknown assertion type " + a.Type
}

func schemaHolds(res StepResult) (bool, string) {
	if res.Schema == nil {
		return false, "step has no output schema"
	}
	rs, err := res.Schema.Resolve(nil)
	if err != nil {
		return false, "schema does not resolve: " + err.Error()
	}
	if err := rs.Validate(res.Output); err != nil {
		return false, firstLine(err.Error())
	}
	return true, "output validates"
}

// fieldHolds applies exactly one of equals, matches or min_items to the value at Path.
func (a Assertion) fieldHolds(out any) (bool, string) {
	v, found := MapScope{"o": out}.Lookup(append([]string{"o"}, strings.Split(a.Path, ".")...))
	if !found {
		return false, "no field " + a.Path
	}
	v = normalize(v)
	switch {
	case a.Equals != nil:
		return v == normalize(a.Equals), fmt.Sprintf("%s = %v, want %v", a.Path, v, a.Equals)
	case a.Matches != "":
		re, err := regexp.Compile(a.Matches)
		return err == nil && re.MatchString(fmt.Sprint(v)), fmt.Sprintf("%s = %v, want match %q", a.Path, v, a.Matches)
	case a.MinItems != nil:
		list, _ := v.([]any)
		return len(list) >= *a.MinItems, fmt.Sprintf("%s has %d items, want >= %d", a.Path, len(list), *a.MinItems)
	}
	return false, "field assertion needs equals, matches or min_items"
}
