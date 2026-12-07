package skilldoc

import (
	"bytes"
	"fmt"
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
	Key      string   `yaml:"key"`
	Title    string   `yaml:"title"`
	Workflow string   `yaml:"workflow"` // A skill name, or "agent:<name>" / "verb:<path>" for what exists already.
	Consumes []string `yaml:"consumes"`
	Produces []string `yaml:"produces"`
	Optional bool     `yaml:"optional"`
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

// Validate reports duplicate or malformed keys, unknown artifact kinds and workflows that known rejects.
func (l *Lifecycle) Validate(path string, known func(workflow string) bool) []Finding {
	var out []Finding
	add := func(msg string) {
		out = append(out, Finding{Path: path, Rule: "lifecycle", Level: LevelMedium, Msg: msg})
	}
	seen := map[string]bool{}
	for _, p := range l.Phases {
		if !textx.ValidSlug(p.Key) || seen[p.Key] {
			add(fmt.Sprintf("phase key %q is not a unique slug", p.Key))
		}
		seen[p.Key] = true
		if known != nil && !isRef(p.Workflow) && !known(p.Workflow) {
			add(fmt.Sprintf("phase %q names unknown workflow %q", p.Key, p.Workflow))
		}
		for _, k := range append(append([]string{}, p.Consumes...), p.Produces...) {
			if !ArtifactKinds[k] {
				add(fmt.Sprintf("phase %q names unknown artifact kind %q", p.Key, k))
			}
		}
	}
	return out
}

// isRef reports a phase that points at an existing agent or verb instead of a skill directory (D11).
func isRef(workflow string) bool {
	return strings.HasPrefix(workflow, "agent:") || strings.HasPrefix(workflow, "verb:")
}
