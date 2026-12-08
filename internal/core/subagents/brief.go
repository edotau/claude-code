package subagents

import (
	"encoding/json"
	"fmt"
	"strings"
	"text/template"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

// BriefSchema is the version of the Brief shape.
const BriefSchema = 2

// Labels shared by Render and BriefText, so the text a leaf reads is the text the SubagentStart check reads back.
const (
	labelRole      = "Role"
	labelGoal      = "Goal"
	labelOwns      = "Owns"
	labelContext   = "Context"
	labelRuledOut  = "Ruled out"
	labelRecall    = "Recall"
	labelDoneCheck = "Done check"
	labelOnBlock   = "On block"
	labelDispatch  = "Dispatch"
	labelBase      = "Base"
	briefReadOnly  = "read-only"
)

// Brief is the cold-start input of one leaf; agent and model live in Route.
type Brief struct {
	Schema int            `json:"schema" yaml:"schema"`
	ID     ids.DispatchID `json:"id,omitempty" yaml:"id"` // stamped before launch
	Route  route.Overlay  `json:"route,omitzero" yaml:"route"`
	// Base is the git revision the leaf starts from; its edits are collected as a patch against it.
	Base          string    `json:"base,omitempty" yaml:"base"`
	AgentType     string    `json:"agent_type,omitempty" yaml:"agent_type,omitempty"`
	Role          BriefRole `json:"role,omitempty" yaml:"role"`
	Goal          string    `json:"goal" yaml:"goal"`
	Owns          []string  `json:"owns,omitempty" yaml:"owns"`
	ReadOnly      bool      `json:"read_only,omitempty" yaml:"read_only"`
	Context       []string  `json:"context,omitempty" yaml:"context"`
	ShellContexts []string  `json:"shell_contexts,omitempty" yaml:"shell_contexts"` // named YAML packs from contexts/<name>.yaml
	RuledOut      []string  `json:"ruled_out,omitempty" yaml:"ruled_out"`
	// Recall points at the notes and guidance sections found for this brief; a leaf opens the ones it needs.
	Recall    []RecallRef      `json:"recall,omitempty" yaml:"recall"`
	DoneCheck string           `json:"done_check" yaml:"done_check"`
	OnBlock   string           `json:"on_block,omitempty" yaml:"on_block"`
	Budget    meter.BudgetSpec `json:"budget,omitzero" yaml:"budget"`
	Input     json.RawMessage  `json:"input,omitempty" yaml:"-"` // a typed step's input
}

// patchContract tells an editing leaf how its work is collected.
const patchContract = "Edit only inside your working directory. Your edits are collected as a patch against Base; " +
	"do not write anywhere else. Edit only the paths under Owns. " +
	"A file you need but do not own is reported in your hand-back, never edited."

// briefTemplate lays the brief out; a required key that is absent fails the execution naming the key.
const briefTemplate = `Goal: {{.goal}}
{{with index . "role"}}Role: {{.}}
{{end}}{{with index . "dispatch"}}Dispatch: {{.}}
{{end}}{{with index . "base"}}Base: {{.}}
{{end}}{{if .read_only}}Owns: read-only
{{else}}Owns:
{{range .owns}}- {{.}}
{{end}}{{end}}{{with index . "context"}}Context:
{{range .}}- {{.}}
{{end}}{{end}}{{with index . "ruled_out"}}Ruled out:
{{range .}}- {{.}}
{{end}}{{end}}{{with index . "recall"}}Recall:
{{range .}}- {{.}}
{{end}}{{end}}Done check: {{.done_check}}
{{with index . "on_block"}}On block: {{.}}
{{end}}{{with index . "contract"}}
{{.}}
{{end}}`

// Render writes the brief as labelled lines; empty optional fields are omitted and missing required fields error.
func (b Brief) Render() (string, error) {
	t, err := template.New("brief").Option("missingkey=error").Parse(briefTemplate)
	if err != nil {
		return "", fmt.Errorf("parse brief template: %w", err)
	}
	var s strings.Builder
	if err := t.Execute(&s, b.fields()); err != nil {
		if miss := b.Missing(); len(miss) > 0 { // name the fields as the brief labels them, not the template keys
			return "", fmt.Errorf("brief is missing: %s", strings.Join(miss, ", "))
		}
		return "", fmt.Errorf("render brief: %w", err)
	}
	return s.String(), nil
}

// fields is the template's view of the brief: a key is present only when its value is set.
func (b Brief) fields() map[string]any {
	m := map[string]any{"read_only": b.ReadOnly}
	set := func(key, value string) {
		if value = strings.TrimSpace(value); value != "" {
			m[key] = value
		}
	}
	set("goal", b.Goal)
	set("role", string(b.Role))
	set("dispatch", string(b.ID))
	set("base", b.Base)
	set("done_check", b.DoneCheck)
	set("on_block", b.OnBlock)
	if len(b.Owns) > 0 && !b.ReadOnly {
		m["owns"] = b.Owns
	} else if b.ReadOnly {
		m["owns"] = []string{}
	}
	if !b.ReadOnly && strings.TrimSpace(b.Base) != "" {
		m["contract"] = patchContract
	}
	if len(b.Context) > 0 {
		m["context"] = b.Context
	}
	if len(b.RuledOut) > 0 {
		m["ruled_out"] = b.RuledOut
	}
	if len(b.Recall) > 0 {
		recall := make([]string, 0, len(b.Recall))
		for _, r := range b.Recall {
			recall = append(recall, r.String())
		}
		m["recall"] = recall
	}
	return m
}

// Missing names the fields a leaf cannot act without: the goal, what it may edit, and the check that proves it done.
func (b Brief) Missing() []string {
	var out []string
	if strings.TrimSpace(b.Goal) == "" {
		out = append(out, "goal")
	}
	if len(b.Owns) == 0 && !b.ReadOnly {
		out = append(out, "owns or read-only")
	}
	if strings.TrimSpace(b.DoneCheck) == "" {
		out = append(out, "done check")
	}
	return out
}

// BriefText is a prompt as a leaf receives it: prose, or the labelled lines Render writes.
type BriefText string

// Brief reads back the labelled lines Render writes; a blank line ends a field, and unlabelled text is ignored.
func (t BriefText) Brief() Brief {
	fields := map[string][]string{}
	cur := ""
	for raw := range strings.SplitSeq(string(t), "\n") {
		line := strings.TrimSpace(raw)
		if label, value, ok := BriefText(line).label(); ok {
			cur, line = label, value
		} else if line == "" {
			cur = ""
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "- "))
		if cur != "" && line != "" {
			fields[cur] = append(fields[cur], line)
		}
	}
	b := Brief{
		Schema: BriefSchema, Role: BriefRole(strings.ToLower(strings.Join(fields[labelRole], " "))),
		Goal: strings.Join(fields[labelGoal], " "), Owns: fields[labelOwns], Context: fields[labelContext],
		RuledOut: fields[labelRuledOut], DoneCheck: strings.Join(fields[labelDoneCheck], "; "),
		OnBlock: strings.Join(fields[labelOnBlock], " "), ID: ids.DispatchID(strings.Join(fields[labelDispatch], " ")),
		Base: strings.Join(fields[labelBase], " "),
	}
	for _, row := range fields[labelRecall] {
		b.Recall = append(b.Recall, RecallText(row).Ref())
	}
	if len(b.Owns) == 1 { // one inline value may list several paths: "Owns: a.go, b.go"
		b.Owns = strings.Split(b.Owns[0], ", ")
	}
	// A scout or reviewer brief says read-only in place of owned paths, on the Owns line or in the goal.
	owns := strings.ToLower(strings.Join(b.Owns, " "))
	if strings.HasPrefix(owns, briefReadOnly) || strings.Contains(strings.ToLower(b.Goal), briefReadOnly) {
		b.ReadOnly, b.Owns = true, nil
	}
	return b
}

// label splits a "Label: value" line for one of the brief's labels, whatever its case.
func (t BriefText) label() (label, value string, ok bool) {
	line := string(t)
	lower := strings.ToLower(line)
	for _, l := range []string{labelRole, labelGoal, labelOwns, labelContext, labelRuledOut, labelRecall, labelDoneCheck, labelOnBlock, labelDispatch, labelBase} {
		if strings.HasPrefix(lower, strings.ToLower(l)+":") {
			return l, strings.TrimSpace(line[len(l)+1:]), true
		}
	}
	return "", "", false
}

// RecallKind says what a recall pointer names.
type RecallKind string

// Recall kinds: a memory note, or a section of a rule, skill or template.
const (
	RecallNote     RecallKind = "note"
	RecallGuidance RecallKind = "guidance"
)

// RecallRef is one pointer of a brief's recall index: enough to open the source, never its text.
type RecallRef struct {
	Kind RecallKind `json:"kind" yaml:"kind"`
	Name string     `json:"name" yaml:"name"`
	Path string     `json:"path" yaml:"path"`
	Why  string     `json:"why,omitempty" yaml:"why"`
}

// String renders the pointer as one brief line: "note <name> (<path>): <why>".
func (r RecallRef) String() string {
	s := strings.TrimSpace(string(r.Kind) + " " + r.Name)
	if r.Path != "" {
		s += " (" + r.Path + ")"
	}
	if r.Why != "" {
		s += ": " + r.Why
	}
	return s
}

// RecallText is one rendered recall line, as String writes it.
type RecallText string

// Ref reads the line back; text it cannot split stays whole in Name, so a hand-written pointer still counts.
func (t RecallText) Ref() RecallRef {
	rest := strings.TrimSpace(string(t))
	var r RecallRef
	for _, k := range []RecallKind{RecallNote, RecallGuidance} {
		if after, ok := strings.CutPrefix(rest, string(k)+" "); ok {
			r.Kind, rest = k, after
		}
	}
	if head, why, ok := strings.Cut(rest, "): "); ok {
		rest, r.Why = head+")", why
	}
	if i := strings.LastIndex(rest, " ("); i >= 0 && strings.HasSuffix(rest, ")") {
		r.Path, rest = rest[i+2:len(rest)-1], rest[:i]
	}
	r.Name = rest
	return r
}
