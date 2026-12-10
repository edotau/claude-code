// Package plan reads authored Markdown plans without treating task positions as identity.
package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Projection status names use the shared work vocabulary, not a second runtime state machine.
const (
	StatusOpen       = status.WorkPending
	StatusInProgress = status.WorkRunning
	StatusDone       = status.WorkPassed
	StatusCanceled   = status.WorkCanceled
)

// Task keeps its source line for projection; ID is an authored key, never a list position.
type Task struct {
	ID         ids.OrderKey      `yaml:"id"`
	Title      string            `yaml:"title"`
	Owns       []string          `yaml:"owns"`
	After      []ids.OrderKey    `yaml:"after"`
	BlockedBy  []ids.OrderKey    `yaml:"blocked_by"`
	Gates      []ids.GateKey     `yaml:"gates"`
	Agent      route.AgentID     `yaml:"agent"`
	Tier       route.Tier        `yaml:"tier"`
	Route      route.Overlay     `yaml:"route"`
	Status     status.WorkStatus `yaml:"status"`
	Hold       string            `yaml:"hold"`
	Flow       string            `yaml:"flow"`
	Verify     string            `yaml:"verify"`
	Findings   string            `yaml:"findings"`
	Brief      *taskBrief        `yaml:"brief"`
	Manual     bool              `yaml:"manual"`
	Inline     bool              `yaml:"inline"`
	SHA        string            `yaml:"sha"`
	Reason     string            `yaml:"reason"`
	Line       int               `yaml:"-"`
	checkbox   bool
	blockStart int
	blockEnd   int
}

// Order converts the authoring view into the scheduler's shared definition.
func (t Task) Order() subagents.Order {
	r := t.Route
	if t.Agent != "" {
		r.Agent = t.Agent
	}
	if t.Tier != "" {
		r.Tier = t.Tier
	}
	return subagents.Order{Key: t.ID, Title: t.Title, Owns: t.Owns, After: Dependencies(t),
		Gates: t.Gates, Hold: t.Hold, Flow: t.Flow, Route: r, Status: t.Status, Verify: t.Verify,
		Findings: t.Findings, Brief: (*subagents.Brief)(t.Brief), Manual: t.Manual, Inline: t.Inline}
}

// taskBrief decodes a task's brief: a mapping is a subagents.Brief; a scalar, as older plans wrote it, is its goal.
type taskBrief subagents.Brief

// UnmarshalYAML keeps unknown brief keys an error, as the task block around it does.
func (b *taskBrief) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*b = taskBrief{Schema: subagents.BriefSchema, Goal: strings.TrimSpace(n.Value)}
		return nil
	}
	var brief subagents.Brief
	if err := strictNode(n, &brief); err != nil {
		return err
	}
	if brief.Schema == 0 {
		brief.Schema = subagents.BriefSchema
	}
	*b = taskBrief(brief)
	return nil
}

// PlanDoc is definition plus the human-readable status projection.
type PlanDoc struct {
	Path  string
	ID    ids.PlanID
	Title string
	Tasks []Task
	Gates map[ids.GateKey]status.GateStatus
}

var checkbox = regexp.MustCompile(`^(\s*[-*] \[)([ xX])(\]\s+)(.*)$`)
var taskHead = regexp.MustCompile(`^(?:Phase\s+)?([0-9]+\.[0-9]+[a-z]?|R[0-9]+|[a-z][a-z0-9-]*)(?:[\s:]+|$)(.*)$`)
var trailingSHA = regexp.MustCompile(`\s+\(([0-9a-fA-F]{7,64})\)\s*$`)

// Read reads a specific plan; discovery is exclusively through Discovery.
func Read(path string) (PlanDoc, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return PlanDoc{}, fmt.Errorf("read plan: %w", err)
	}
	return Parse(path, src)
}

// Parse accepts legacy checkbox attributes and strict YAML task blocks, including blocks under a checkbox.
func Parse(path string, src []byte) (PlanDoc, error) {
	d := PlanDoc{Path: path, ID: stem(path), Gates: map[ids.GateKey]status.GateStatus{}}
	raw := unix(string(src))
	fm, body, has := textx.SplitFrontmatter(raw)
	offset := 0
	if has {
		var header struct {
			ID    ids.PlanID `yaml:"id"`
			Title string     `yaml:"title"`
		}
		if err := yaml.Unmarshal([]byte(fm), &header); err != nil {
			return d, err
		}
		if header.ID != "" {
			d.ID = header.ID
		}
		d.Title = header.Title
		offset = strings.Count(raw[:len(raw)-len(body)], "\n")
	}
	if err := d.scan(body, offset); err != nil {
		return d, err
	}
	return d, validate(d)
}

func (d *PlanDoc) scan(body string, offset int) error {
	lines := strings.Split(body, "\n")
	parent := -1
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if marker, lang := fence(line); marker != "" {
			end, err := blockEnd(lines, i, marker)
			if err != nil {
				return err
			}
			if lang == "yaml" || lang == "yml" {
				if err := d.taskBlock(strings.Join(lines[i+1:end], "\n"), parent, i+offset+1, end+offset+1); err != nil {
					return err
				}
			}
			i, parent = end, -1
			continue
		}
		if checkbox.MatchString(lines[i]) {
			parent = d.taskLine(lines[i], i+offset+1)
		}
		if strings.HasPrefix(line, "#") {
			parent = -1
		}
	}
	return nil
}

// stem is the plan id a file name carries: its base name without the extension.
func stem(path string) ids.PlanID {
	return ids.PlanID(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
}

// unix gives every reader of a plan the same line ends; Tick alone writes the file's own back.
func unix(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

func fence(line string) (string, string) {
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return "", ""
	}
	n := len(line) - len(strings.TrimLeft(line, line[:1]))
	if n < 3 {
		return "", ""
	}
	return line[:n], strings.TrimSpace(line[n:])
}

func blockEnd(lines []string, start int, marker string) (int, error) {
	for i := start + 1; i < len(lines); i++ {
		m, rest := fence(strings.TrimSpace(lines[i]))
		if len(m) >= len(marker) && m[0] == marker[0] && rest == "" {
			return i, nil
		}
	}
	return 0, fmt.Errorf("plan line %d: unclosed fence", start+1)
}

func (d *PlanDoc) taskLine(line string, n int) int {
	m := checkbox.FindStringSubmatch(line)
	body := strings.TrimSpace(m[4])
	clean := strings.ReplaceAll(body, "~~", "")
	first := strings.Fields(clean)
	if len(first) > 0 && ids.GateKey(first[0]).IsValid() {
		s := status.GateOpen
		if m[2] != " " {
			s = status.GateAnswered
		}
		if strings.Contains(body, "~~") {
			s = status.GateDropped
		}
		d.Gates[ids.GateKey(first[0])] = s
		return -1
	}
	head := taskHead.FindStringSubmatch(clean)
	if head == nil {
		return -1
	}
	t := Task{ID: ids.OrderKey(head[1]), Status: status.WorkPending, Line: n, checkbox: true}
	parts := strings.Split(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(head[2]), "—")), " — ")
	t.Title = strings.TrimSpace(trailingSHA.ReplaceAllString(parts[0], ""))
	if m[2] != " " {
		t.Status = status.WorkPassed
	}
	if strings.Contains(body, "~~") {
		t.Status = status.WorkCanceled
	}
	if strings.Contains(body, "— IN_PROGRESS") {
		t.Status = status.WorkRunning
	}
	for _, part := range parts[1:] {
		readAttribute(&t, part)
	}
	d.Tasks = append(d.Tasks, t)
	return len(d.Tasks) - 1
}

func readAttribute(t *Task, attr string) {
	key, value, ok := strings.Cut(attr, ":")
	if !ok {
		return
	}
	value = strings.TrimSpace(trailingSHA.ReplaceAllString(value, ""))
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "owns":
		t.Owns = splitList(value)
	case "blocked by", "blocked_by", "after":
		for _, dep := range splitList(value) {
			t.BlockedBy = append(t.BlockedBy, ids.OrderKey(dep))
		}
	case "gates":
		for _, gate := range splitList(value) {
			t.Gates = append(t.Gates, ids.GateKey(gate))
		}
	case "agent":
		t.Agent = route.AgentID(value)
	case "tier":
		t.Tier = route.Tier(value)
	case "hold":
		t.Hold = value
	}
}

func splitList(value string) []string {
	if strings.EqualFold(value, "none") || value == "-" {
		return nil
	}
	value = strings.ReplaceAll(value, "Phase ", "")
	var out []string
	for _, s := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' }) {
		if s = strings.Trim(strings.TrimSpace(s), "`[]\"'"); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (d *PlanDoc) taskBlock(raw string, parent, start, end int) error {
	var node yaml.Node
	dec := yaml.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&node); err != nil && err != io.EOF {
		return fmt.Errorf("plan line %d: %w", start, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("plan line %d: multiple YAML documents", start)
	}
	nodes := taskNodes(&node, parent >= 0)
	for _, n := range nodes {
		var t Task
		if parent >= 0 {
			t = d.Tasks[parent]
		}
		if err := strictNode(n, &t); err != nil {
			return fmt.Errorf("plan line %d: %w", start, err)
		}
		if parent >= 0 {
			prev := d.Tasks[parent]
			if t.ID != prev.ID {
				return fmt.Errorf("plan line %d: block id differs from checkbox", start)
			}
			t.Status, t.Line, t.checkbox = prev.Status, prev.Line, true
			d.Tasks[parent] = t
			parent = -1
			continue
		}
		t.Line, t.blockStart, t.blockEnd = start+n.Line, start, end
		t.Status = NormalizeStatus(t.Status)
		d.Tasks = append(d.Tasks, t)
	}
	return nil
}

func taskNodes(n *yaml.Node, attached bool) []*yaml.Node {
	if n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		return taskNodes(n.Content[0], attached)
	}
	if n.Kind == yaml.SequenceNode {
		return taskSequence(n)
	}
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(n.Content); i += 2 {
		switch n.Content[i].Value {
		case "tasks":
			return taskNodes(n.Content[i+1], false)
		case "id":
			return []*yaml.Node{n}
		}
	}
	if attached {
		return []*yaml.Node{n}
	}
	return nil
}

func taskSequence(n *yaml.Node) []*yaml.Node {
	for _, item := range n.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i < len(item.Content); i += 2 {
			if item.Content[i].Value == "id" {
				return n.Content
			}
		}
	}
	return nil
}

func strictNode(n *yaml.Node, dst any) error {
	raw, err := yaml.Marshal(n)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("task block contains multiple documents")
	}
	return nil
}

// NormalizeStatus maps a plan's status words (open, done, in_progress) onto status.WorkStatus values.
func NormalizeStatus(s status.WorkStatus) status.WorkStatus {
	switch strings.ToLower(string(s)) {
	case "", "open":
		return status.WorkPending
	case "done":
		return status.WorkPassed
	case "in_progress":
		return status.WorkRunning
	}
	return status.WorkStatus(strings.ToLower(string(s)))
}

func validate(d PlanDoc) error {
	seen := map[ids.OrderKey]bool{}
	for _, t := range d.Tasks {
		if !validTask(t) || seen[t.ID] {
			return fmt.Errorf("plan line %d: invalid or duplicate task %q", t.Line, t.ID)
		}
		seen[t.ID] = true
	}
	for _, t := range d.Tasks {
		for _, dep := range Dependencies(t) {
			if !seen[dep] || dep == t.ID {
				return fmt.Errorf("task %s: invalid dependency %q", t.ID, dep)
			}
		}
	}
	return nil
}

func validTask(t Task) bool {
	return t.ID.IsValid() && t.Title != "" && t.Status.IsValid() && t.Order().Route.Valid()
}
