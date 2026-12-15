package subagents

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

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
	Key    ids.OrderKey   `json:"key,omitempty" yaml:"key,omitempty"`
	After  []ids.OrderKey `json:"after,omitempty" yaml:"after,omitempty"`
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
	"do not write anywhere else."

// ownsContract tells an editing leaf what to do with a path it needs outside Owns.
const ownsContract = "Edit only the paths under Owns. A file you need but do not own is never edited, even when the " +
	"goal names it: stop before editing it and hand back status NEEDS_CONTEXT with each such path in needs_owns."

// Render writes the brief as labelled lines; empty optional fields are omitted and missing required fields error.
func (b Brief) Render() (string, error) {
	if miss := b.Missing(); len(miss) > 0 {
		return "", fmt.Errorf("brief is missing: %s", strings.Join(miss, ", "))
	}
	withPatch := !b.ReadOnly && strings.TrimSpace(b.Base) != ""
	withOwns := !b.ReadOnly && len(b.Owns) > 0
	patchLen := 0
	if withPatch {
		patchLen += len(patchContract) + 2
	}
	if withOwns {
		patchLen += len(ownsContract) + 2
	}
	var s strings.Builder
	items := len(b.Owns) + len(b.Context) + len(b.RuledOut)
	s.Grow(256 + len(b.Goal) + len(b.DoneCheck) + len(b.OnBlock) + patchLen + 32*items)
	b.writeField(&s, labelGoal, b.Goal)
	b.writeField(&s, labelRole, string(b.Role))
	b.writeField(&s, labelDispatch, string(b.ID))
	b.writeField(&s, labelBase, b.Base)
	if b.ReadOnly {
		s.WriteString("Owns: read-only\n")
	} else {
		b.writeList(&s, labelOwns, b.Owns)
	}
	b.writeList(&s, labelContext, b.Context)
	b.writeList(&s, labelRuledOut, b.RuledOut)
	if len(b.Recall) > 0 {
		s.WriteString("Recall:\n")
		for _, r := range b.Recall {
			s.WriteString("- ")
			r.writeTo(&s)
			s.WriteByte('\n')
		}
	}
	b.writeField(&s, labelDoneCheck, b.DoneCheck)
	b.writeField(&s, labelOnBlock, b.OnBlock)
	if withPatch {
		s.WriteString("\n" + patchContract + "\n")
	}
	if withOwns {
		s.WriteString("\n" + ownsContract + "\n")
	}
	return s.String(), nil
}

func (*Brief) writeField(s *strings.Builder, label, value string) {
	if value = strings.TrimSpace(value); value != "" {
		s.WriteString(label)
		s.WriteString(": ")
		s.WriteString(value)
		s.WriteByte('\n')
	}
}

func (*Brief) writeList(s *strings.Builder, label string, items []string) {
	if len(items) == 0 {
		return
	}
	s.WriteString(label)
	s.WriteString(":\n")
	for _, it := range items {
		s.WriteString("- ")
		s.WriteString(it)
		s.WriteByte('\n')
	}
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

type briefScalar struct {
	first string
	more  strings.Builder
}

func (s *briefScalar) add(sep, line string) {
	if s.more.Len() > 0 {
		s.more.WriteString(sep)
		s.more.WriteString(line)
		return
	}
	if s.first == "" {
		s.first = line
		return
	}
	s.more.Grow(len(s.first) + len(sep) + len(line) + 32)
	s.more.WriteString(s.first)
	s.more.WriteString(sep)
	s.more.WriteString(line)
}

func (s *briefScalar) value() string {
	if s.more.Len() > 0 {
		return s.more.String()
	}
	return s.first
}

type briefScalars struct {
	role, goal, doneCheck, onBlock, dispatch, base briefScalar
}

// Brief reads back the labelled lines Render writes; a blank line ends a field, and unlabelled text is ignored.
func (t BriefText) Brief() Brief {
	b := Brief{Schema: BriefSchema}
	var sc briefScalars
	cur := ""
	for raw := range strings.SplitSeq(string(t), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			cur = ""
			continue
		}
		if label, value, ok := BriefText(line).label(); ok {
			cur, line = label, value
		}
		if item, ok := strings.CutPrefix(line, "- "); ok {
			line = strings.TrimSpace(item)
		}
		if cur != "" && line != "" {
			t.appendField(&b, &sc, cur, line)
		}
	}
	b.Role = BriefRole(strings.ToLower(sc.role.value()))
	b.Goal = sc.goal.value()
	b.DoneCheck = sc.doneCheck.value()
	b.OnBlock = sc.onBlock.value()
	b.ID = ids.DispatchID(sc.dispatch.value())
	b.Base = sc.base.value()
	if len(b.Owns) == 1 && strings.Contains(b.Owns[0], ", ") { // one inline value may list several paths: "Owns: a.go, b.go"
		b.Owns = strings.Split(b.Owns[0], ", ")
	}
	// A scout or reviewer brief says read-only in place of owned paths, on the Owns line or in the goal.
	if BriefText.ownsReadOnly("", b.Owns) || (len(b.Owns) == 0 && BriefText(b.Goal).containsFold(briefReadOnly)) {
		b.ReadOnly, b.Owns = true, nil
	}
	return b
}

func (BriefText) appendField(b *Brief, sc *briefScalars, cur, line string) {
	switch cur {
	case labelRole:
		sc.role.add(" ", line)
	case labelGoal:
		sc.goal.add(" ", line)
	case labelOwns:
		b.Owns = append(b.Owns, line)
	case labelContext:
		b.Context = append(b.Context, line)
	case labelRuledOut:
		b.RuledOut = append(b.RuledOut, line)
	case labelRecall:
		b.Recall = append(b.Recall, RecallText(line).Ref())
	case labelDoneCheck:
		sc.doneCheck.add("; ", line)
	case labelOnBlock:
		sc.onBlock.add(" ", line)
	case labelDispatch:
		sc.dispatch.add(" ", line)
	case labelBase:
		sc.base.add(" ", line)
	}
}

func (BriefText) ownsReadOnly(owns []string) bool {
	if len(owns) == 0 {
		return false
	}
	first := owns[0]
	return len(first) >= len(briefReadOnly) && strings.EqualFold(first[:len(briefReadOnly)], briefReadOnly)
}

func (t BriefText) containsFold(sub string) bool {
	s := string(t)
	if len(sub) == 0 {
		return true
	}
	for i := range len(s) {
		if s[i] >= 0x80 {
			return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
		}
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		match := true
		for k := range len(sub) {
			sc, wc := s[i+k], sub[k]
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if wc >= 'A' && wc <= 'Z' {
				wc += 'a' - 'A'
			}
			if sc != wc {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// label splits a "Label: value" line for one of the brief's labels, whatever its case.
func (t BriefText) label() (label, value string, ok bool) {
	if strings.HasPrefix(string(t), "- ") {
		return "", "", false
	}
	head, rest, found := strings.Cut(string(t), ":")
	if !found || len(head) > len(labelDoneCheck) {
		return "", "", false
	}
	labels := []string{
		labelRole, labelGoal, labelOwns, labelContext, labelRuledOut,
		labelRecall, labelDoneCheck, labelOnBlock, labelDispatch, labelBase,
	}
	if slices.Contains(labels, head) {
		return head, strings.TrimSpace(rest), true
	}
	for _, l := range labels {
		if strings.EqualFold(head, l) {
			return l, strings.TrimSpace(rest), true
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
	var s strings.Builder
	s.Grow(len(r.Kind) + len(r.Name) + len(r.Path) + len(r.Why) + 8)
	r.writeTo(&s)
	return s.String()
}

func (r RecallRef) writeTo(s *strings.Builder) {
	head := strings.TrimSpace(string(r.Kind) + " " + r.Name)
	s.WriteString(head)
	if r.Path != "" {
		s.WriteString(" (")
		s.WriteString(r.Path)
		s.WriteByte(')')
	}
	if r.Why != "" {
		s.WriteString(": ")
		s.WriteString(r.Why)
	}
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
	if i := strings.Index(rest, "): "); i >= 0 {
		rest, r.Why = rest[:i+1], rest[i+3:]
	}
	if i := strings.LastIndex(rest, " ("); i >= 0 && strings.HasSuffix(rest, ")") {
		r.Path, rest = rest[i+2:len(rest)-1], rest[:i]
	}
	r.Name = rest
	return r
}
