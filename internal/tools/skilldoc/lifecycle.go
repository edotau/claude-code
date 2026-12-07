package skilldoc

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/platform/textx"
)

// Lifecycle is skills/lifecycle.yaml: an ordered list of workflows with the artifact kinds they pass on.
type Lifecycle struct {
	Schema int     `yaml:"schema"`
	Name   string  `yaml:"name"`
	Phases []Phase `yaml:"phases"`
}

// Phase is one lifecycle step; consumes describes order and is never enforced.
type Phase struct {
	Key      string   `yaml:"key" json:"key"`
	Title    string   `yaml:"title" json:"title,omitempty"`
	Workflow string   `yaml:"workflow" json:"workflow"` // A skill name, or "agent:<name>" / "verb:<path>" for what exists already.
	Consumes []string `yaml:"consumes" json:"consumes,omitempty"`
	Produces []string `yaml:"produces" json:"produces,omitempty"`
	Optional bool     `yaml:"optional" json:"optional,omitempty"`
}

// ArtifactKinds are the values of consumes and produces.
var ArtifactKinds = map[string]bool{
	"task-brief": true, "context-brief": true, "research": true, "plan": true, "brief": true, "diff": true,
	"review-ledger": true, "commit": true, "test-result": true, "contract": true, "report": true, "schema-output": true,
}

// ParseLifecycle decodes lifecycle.yaml strictly.
func ParseLifecycle(src []byte) (*Lifecycle, error) {
	var l Lifecycle
	dec := yaml.NewDecoder(bytes.NewReader(src))
	dec.KnownFields(true)
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("skilldoc: lifecycle: %s", firstLine(err.Error()))
	}
	return &l, nil
}

// Validate reports duplicate or malformed keys, unknown artifact kinds, workflows that known rejects, and
// consumed kinds no earlier phase produces; known nil skips the workflow check.
func (l *Lifecycle) Validate(path string, known func(workflow string) bool) []Finding {
	var out []Finding
	add := func(msg string) {
		out = append(out, Finding{Path: path, Rule: "lifecycle", Level: LevelMedium, Msg: msg})
	}
	seen, made := map[string]bool{}, map[string]bool{}
	for _, p := range l.Phases {
		if !textx.ValidSlug(p.Key) || seen[p.Key] {
			add(fmt.Sprintf("phase key %q is not a unique slug", p.Key))
		}
		seen[p.Key] = true
		if known != nil && !known(p.Workflow) {
			add(fmt.Sprintf("phase %q names unknown workflow %q", p.Key, p.Workflow))
		}
		for _, k := range append(append([]string{}, p.Consumes...), p.Produces...) {
			if !ArtifactKinds[k] {
				add(fmt.Sprintf("phase %q names unknown artifact kind %q", p.Key, k))
			}
		}
		for _, k := range p.Consumes {
			if ArtifactKinds[k] && !made[k] {
				add(fmt.Sprintf("phase %q consumes %q that no earlier phase produces", p.Key, k))
			}
		}
		for _, k := range p.Produces {
			made[k] = true
		}
	}
	return out
}

// KnownWorkflow resolves a phase workflow under root: skills/<name>/SKILL.md, agents/<name>.md, or a verb path
// that verb accepts (its words after "verb:"); verb nil rejects every verb.
func KnownWorkflow(root string, verb func(words []string) bool) func(workflow string) bool {
	return func(workflow string) bool {
		if name, ok := strings.CutPrefix(workflow, "agent:"); ok {
			return filepath.Base(name) == name && name != "." && fileExists(filepath.Join(root, "agents", name+".md"))
		}
		if path, ok := strings.CutPrefix(workflow, "verb:"); ok {
			return verb != nil && verb(strings.Fields(path))
		}
		return textx.ValidSlug(workflow) && fileExists(filepath.Join(root, "skills", workflow, "SKILL.md"))
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
