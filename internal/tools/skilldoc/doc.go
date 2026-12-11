// Package skilldoc parses and validates SKILL.md, scenarios.yaml and lifecycle.yaml; findings report, never block.
package skilldoc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// Level ranks a finding using the canonical harness severity enum.
type Level = status.Severity

// Finding levels.
const (
	LevelHigh   = status.SeverityHigh
	LevelMedium = status.SeverityMedium
	LevelLow    = status.SeverityLow
)

// Finding is one problem in a skill document; Line is 1-based and 0 when the file as a whole is meant.
type Finding struct {
	Path  string `json:"path"`
	Line  int    `json:"line,omitempty"`
	Rule  string `json:"rule"`
	Level Level  `json:"level"`
	Msg   string `json:"msg"`
}

// Kind tells instructions an agent follows (prose) from typed stages an engine runs (workflow).
type Kind string

// Skill kinds.
const (
	KindProse    Kind = "prose"
	KindWorkflow Kind = "workflow"
)

// Doc is one parsed skill directory.
type Doc struct {
	Name      string
	Dir       string
	Front     Frontmatter
	Kind      Kind
	Sections  []Section
	Stages    []Stage
	Scenarios *ScenarioFile
	Refs      []string // files under references/, slash paths relative to Dir
	Lines     int      // SKILL.md lines, fenced stage blocks excluded
	Problems  []Finding
}

// Section is one heading of levels 2 to 4 with the text up to the next such heading.
type Section struct {
	Heading string
	Level   int
	Body    string
	Line    int
}

// Loop configures repeated execution of a workflow document inside Engine.Run.
type Loop struct {
	MaxIter   int      `yaml:"max_iter"`
	Until     []string `yaml:"until"`
	Unchanged string   `yaml:"unchanged"`
}

// Frontmatter keeps unknown vendor keys out on purpose: only typed keys are read.
type Frontmatter struct {
	Name        string               `yaml:"name"`
	Description string               `yaml:"description"`
	Schema      int                  `yaml:"schema"`
	Inputs      map[string]InputSpec `yaml:"inputs"`
	Loop        Loop                 `yaml:"loop"`
	Parallel    string               `yaml:"parallel"`
	Route       route.Overlay        `yaml:"route"`
	Writes      []string             `yaml:"writes"`
	Uses        []string             `yaml:"uses"`
	Schedule    Schedule             `yaml:"schedule"`
	Metadata    Metadata             `yaml:"metadata"`
	License     string               `yaml:"license"`
	AllowedTool StringList           `yaml:"allowed-tools"`
	ArgHint     string               `yaml:"argument-hint"`
	NoModel     bool                 `yaml:"disable-model-invocation"`
}

// Metadata holds index keys; paths may be written as one comma-joined string.
type Metadata struct {
	Scope   string     `yaml:"scope"`
	Paths   StringList `yaml:"paths"`
	Version string     `yaml:"version"`
}

// InputSpec is one workflow argument.
type InputSpec struct {
	Type        string   `yaml:"type"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Description string   `yaml:"description"`
	Enum        []string `yaml:"enum"`
}

// StringList decodes a YAML list or one comma-joined string.
type StringList []string

// UnmarshalYAML accepts a scalar (split on commas) or a sequence of scalars.
func (s *StringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		for p := range strings.SplitSeq(n.Value, ",") {
			if p = strings.TrimSpace(p); p != "" {
				*s = append(*s, p)
			}
		}
		return nil
	}
	var list []string
	if err := n.Decode(&list); err != nil {
		return err
	}
	*s = list
	return nil
}

// ParseDir reads dir/SKILL.md, the optional scenarios.yaml and the references listing.
func ParseDir(dir string) (*Doc, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("skilldoc: %w", err)
	}
	src, err := os.ReadFile(filepath.Join(abs, "SKILL.md"))
	if err != nil {
		return nil, fmt.Errorf("skilldoc: %w", err)
	}
	d := Parse(filepath.Base(abs), src)
	d.Dir = abs
	d.loadScenarios()
	d.Refs = listRefs(abs)
	return d, nil
}

// loadScenarios reads scenarios.yaml when present; a failure becomes a problem, not an error.
func (d *Doc) loadScenarios() {
	path := filepath.Join(d.Dir, "scenarios.yaml")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		d.Problems = append(d.Problems, Finding{Path: path, Rule: "scenario", Level: LevelMedium, Msg: err.Error()})
		return
	}
	sf, err := ParseScenarios(raw)
	if err != nil {
		d.Problems = append(d.Problems, Finding{Path: path, Rule: "scenario", Level: LevelHigh, Msg: err.Error()})
		return
	}
	d.Scenarios = sf
}

// listRefs returns files under references/ as slash paths; a missing directory is empty.
func listRefs(dir string) []string {
	var out []string
	root := filepath.Join(dir, "references")
	_ = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		if rel, rerr := filepath.Rel(dir, p); rerr == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	return out
}

// StageByRef finds a stage by "key" or nested "parent/key"; nil when absent.
func (d *Doc) StageByRef(ref string) *Stage {
	parent, child, nested := strings.Cut(ref, "/")
	for i := range d.Stages {
		if d.Stages[i].Key != parent {
			continue
		}
		if !nested {
			return &d.Stages[i]
		}
		for j := range d.Stages[i].Steps {
			if d.Stages[i].Steps[j].Key == child {
				return &d.Stages[i].Steps[j]
			}
		}
	}
	return nil
}
