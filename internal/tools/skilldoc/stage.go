package skilldoc

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

// StageKind is what runs a stage; skilldoc owns the only stage schema since core/subagents dropped its copy.
type StageKind string

// Stage kinds.
const (
	StageBuiltin StageKind = "builtin"
	StageAgent   StageKind = "agent"
	StageFanOut  StageKind = "fan_out"
	StageGate    StageKind = "gate"
)

// Performer says who does an agent or fan_out stage.
type Performer string

// Performers.
const (
	PerformerRoot   Performer = "root"
	PerformerWorker Performer = "worker"
	PerformerScout  Performer = "scout"
)

// Stage is the typed block under one Step heading. Decoding is strict: an unknown key is an error.
type Stage struct {
	Key         string            `yaml:"key"`
	Kind        StageKind         `yaml:"kind"`
	Use         string            `yaml:"use"`
	Performer   Performer         `yaml:"performer"`
	AgentType   string            `yaml:"agent_type"`
	PoolRole    route.PoolRole    `yaml:"pool_role"`
	Context     string            `yaml:"context"`
	Material    []ArtifactRef     `yaml:"material"`
	Rubric      string            `yaml:"rubric"`
	ReadOnly    bool              `yaml:"read_only"`
	Route       route.Overlay     `yaml:"route"`
	Uses        []string          `yaml:"uses"`
	Input       SchemaRef         `yaml:"input"`
	Output      SchemaRef         `yaml:"output"`
	Template    string            `yaml:"template"`
	TemplateBy  string            `yaml:"template_by"`
	Needs       []string          `yaml:"needs"`
	When        string            `yaml:"when"`
	Over        string            `yaml:"over"`
	MaxParallel int               `yaml:"max_parallel"`
	Order       string            `yaml:"order"`
	InputFrom   map[string]string `yaml:"input_from"`
	Owns        []string          `yaml:"owns"`
	Steps       []Stage           `yaml:"steps"`
	Include     string            `yaml:"include"`
	OnFail      OnFail            `yaml:"on_fail"`
	Check       []string          `yaml:"check"`
	Question    string            `yaml:"question"`
	Options     []string          `yaml:"options"`
	Recommended *int              `yaml:"recommended"`
	Multi       bool              `yaml:"multi"`
	Holds       []string          `yaml:"holds"`
	Timeout     time.Duration     `yaml:"timeout"`
	AutoMemory  bool              `yaml:"auto_memory"`
	Limits      LimitList         `yaml:"limits"`

	Cond  *When  `yaml:"-"` // parsed When; nil when absent
	Prose string `yaml:"-"` // the performer's prompt: section text outside fenced blocks
	Line  int    `yaml:"-"` // 1-based line of the block's first line
}

// ArtifactRef names a file a fresh performer receives.
type ArtifactRef struct {
	Kind   string    `yaml:"kind"`
	Path   string    `yaml:"path"`
	Schema SchemaRef `yaml:"schema"`
}

// OnFail is what a failed step becomes.
type OnFail struct {
	Retry     int    `yaml:"retry"`
	Then      string `yaml:"then"` // fail | placeholder | repair
	Text      string `yaml:"text"`
	Stage     string `yaml:"stage"`
	MaxRounds int    `yaml:"max_rounds"`
}

// LimitList is a stage's report-only caps; meter.Limit has JSON tags only, so yaml decodes through stageLimit.
type LimitList []meter.Limit

// stageLimit is the yaml shape of one meter.Limit.
type stageLimit struct {
	Name     string            `yaml:"name"`
	Budget   meter.Budget      `yaml:"budget"`
	Scope    meter.LimitScope  `yaml:"scope"`
	Provider string            `yaml:"provider"`
	Profile  string            `yaml:"profile"`
	Ceiling  int64             `yaml:"ceiling"`
	WarnAt   int64             `yaml:"warn_at"`
	Action   meter.LimitAction `yaml:"action"`
}

// UnmarshalYAML decodes strictly (Node.Load does not inherit the outer KnownFields); empty action is report.
func (l *LimitList) UnmarshalYAML(n *yaml.Node) error {
	var raw []stageLimit
	if err := n.Load(&raw, yaml.WithKnownFields()); err != nil {
		return err
	}
	out := make(LimitList, len(raw))
	for i, r := range raw {
		out[i] = meter.Limit{Name: r.Name, Budget: r.Budget, Scope: cmp.Or(r.Scope, meter.ScopeStage),
			Provider: r.Provider, Profile: r.Profile, Ceiling: r.Ceiling, WarnAt: r.WarnAt,
			Action: cmp.Or(r.Action, meter.ActionReport), Source: "stage"}
	}
	*l = out
	return nil
}

// readStages turns each Step section's single yaml block into a Stage.
func (d *Doc) readStages(sc scanned) {
	var steps []int
	for i, s := range sc.sections {
		if _, _, ok := stepHeading(s); ok {
			steps = append(steps, i)
		}
	}
	if !anyYAML(sc, steps) {
		return
	}
	for _, i := range steps {
		st, ok := d.stepBlock(sc, i)
		if !ok {
			continue
		}
		ref, _, _ := stepHeading(sc.sections[i])
		if sc.sections[i].Level == 3 {
			d.addTop(ref, st)
		} else {
			d.addNested(ref, st)
		}
	}
	if len(d.Stages) > 0 {
		d.Kind = KindWorkflow
	}
}

// anyYAML reports whether any step section carries a yaml block; none means a prose skill.
func anyYAML(sc scanned, steps []int) bool {
	for _, i := range steps {
		for _, b := range sc.blocks[i] {
			if isYAML(b.lang) {
				return true
			}
		}
	}
	return false
}

// stepBlock decodes the one yaml block of section i; ok is false when it is missing or malformed.
func (d *Doc) stepBlock(sc scanned, i int) (Stage, bool) {
	sec := sc.sections[i]
	var yb []block
	for _, b := range sc.blocks[i] {
		if isYAML(b.lang) {
			yb = append(yb, b)
		}
	}
	if len(yb) != 1 {
		d.problem(sec.Line, "stage-block", LevelHigh, fmt.Sprintf("%q needs exactly one yaml block, found %d", sec.Heading, len(yb)))
		return Stage{}, false
	}
	var st Stage
	dec := yaml.NewDecoder(strings.NewReader(yb[0].text))
	dec.KnownFields(true)
	if err := dec.Decode(&st); err != nil {
		d.problem(yb[0].line, "stage-block", LevelHigh, fmt.Sprintf("%q: %s", sec.Heading, firstLine(err.Error())))
		return Stage{}, false
	}
	st.Prose, st.Line = sc.prose[i], yb[0].line
	d.parseWhens(&st)
	return st, true
}

// parseWhens parses every `when` of st and its nested steps; a syntax error is a decode problem.
func (d *Doc) parseWhens(st *Stage) {
	if st.When != "" {
		w, err := ParseWhen(st.When)
		if err != nil {
			d.problem(st.Line, "stage-block", LevelHigh, fmt.Sprintf("step %q when: %v", st.Key, err))
		} else {
			st.Cond = &w
		}
	}
	for i := range st.Steps {
		st.Steps[i].Line = st.Line
		d.parseWhens(&st.Steps[i])
	}
}

// addTop appends a top-level stage after checking the heading key against the block key.
func (d *Doc) addTop(ref string, st Stage) {
	if st.Key != ref {
		d.problem(st.Line, "stage-key", LevelHigh, fmt.Sprintf("heading key %q differs from block key %q", ref, st.Key))
	}
	if d.StageByRef(st.Key) != nil {
		d.problem(st.Line, "stage-key", LevelHigh, fmt.Sprintf("duplicate stage key %q", st.Key))
		return
	}
	d.Stages = append(d.Stages, st)
}

// addNested attaches the prose of a `#### Step parent/key` block to the parent's nested step (D10).
func (d *Doc) addNested(ref string, st Stage) {
	_, child, _ := strings.Cut(ref, "/")
	if st.Key != child {
		d.problem(st.Line, "stage-key", LevelHigh, fmt.Sprintf("heading key %q differs from block key %q", child, st.Key))
		return
	}
	target := d.StageByRef(ref)
	if target == nil {
		d.problem(st.Line, "stage-ref", LevelHigh, fmt.Sprintf("nested heading %q names no step of its parent", ref))
		return
	}
	target.Prose = st.Prose
}
