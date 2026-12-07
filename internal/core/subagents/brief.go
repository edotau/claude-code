package subagents

import "strings"

// BriefSchema is the version of the Brief shape.
const BriefSchema = 1

// Labels shared by Render and BriefText, so the text a leaf reads is the text the SubagentStart check reads back.
const (
	labelRole      = "Role"
	labelGoal      = "Goal"
	labelOwns      = "Owns"
	labelContext   = "Context"
	labelRuledOut  = "Ruled out"
	labelDoneCheck = "Done check"
	labelOnBlock   = "On block"
	briefReadOnly  = "read-only"
)

// Brief is the cold-start input of one leaf; the route travels as dispatch flags, never in the brief.
type Brief struct {
	Schema    int       `json:"schema" yaml:"schema"`
	Role      BriefRole `json:"role,omitempty" yaml:"role"`
	Goal      string    `json:"goal" yaml:"goal"`
	Owns      []string  `json:"owns,omitempty" yaml:"owns"`
	ReadOnly  bool      `json:"read_only,omitempty" yaml:"read_only"`
	Context   []string  `json:"context,omitempty" yaml:"context"`
	RuledOut  []string  `json:"ruled_out,omitempty" yaml:"ruled_out"`
	DoneCheck string    `json:"done_check" yaml:"done_check"`
	OnBlock   string    `json:"on_block,omitempty" yaml:"on_block"`
}

// Render writes the brief as labelled lines; an empty field is left out, and a read-only brief names no owned path.
func (b Brief) Render() string {
	var s strings.Builder
	line := func(label, value string) {
		if value = strings.TrimSpace(value); value != "" {
			s.WriteString(label + ": " + value + "\n")
		}
	}
	list := func(label string, rows []string) {
		if len(rows) == 0 {
			return
		}
		s.WriteString(label + ":\n")
		for _, r := range rows {
			s.WriteString("- " + r + "\n")
		}
	}
	line(labelGoal, b.Goal) // first, so a dispatch record's description (the task's first line) names the goal
	line(labelRole, string(b.Role))
	if b.ReadOnly {
		line(labelOwns, briefReadOnly)
	} else {
		list(labelOwns, b.Owns)
	}
	list(labelContext, b.Context)
	list(labelRuledOut, b.RuledOut)
	line(labelDoneCheck, b.DoneCheck)
	line(labelOnBlock, b.OnBlock)
	return s.String()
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
		OnBlock: strings.Join(fields[labelOnBlock], " "),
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
	for _, l := range []string{labelRole, labelGoal, labelOwns, labelContext, labelRuledOut, labelDoneCheck, labelOnBlock} {
		if strings.HasPrefix(lower, strings.ToLower(l)+":") {
			return l, strings.TrimSpace(line[len(l)+1:]), true
		}
	}
	return "", "", false
}
