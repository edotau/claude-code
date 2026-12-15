// Package plan reads authored Markdown plans without treating task positions as identity.
package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/workflow"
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
	m, n, info := textx.CodeFence(line)
	if n < 3 {
		return "", ""
	}
	return strings.Repeat(string(m), n), info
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
		if match := trailingSHA.FindStringSubmatch(clean); match != nil {
			t.SHA = match[1]
		}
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
	if err := dec.Decode(&extra); err == nil {
		return fmt.Errorf("plan line %d: multiple YAML documents", start)
	} else if err != io.EOF {
		return fmt.Errorf("plan line %d: %w", start, err)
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
	if err := dec.Decode(&extra); err == nil {
		return errors.New("task block contains multiple documents")
	} else if err != io.EOF {
		return err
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

// Discovery retains the single plan resolver's snapshot, including explicit, environment and vault overrides.
type Discovery struct{ Paths paths.PlansPaths }

func NewDiscovery(repo, plans, drafts string, vaultEnv map[string]string) Discovery {
	return Discovery{Paths: paths.ResolvePlans(repo, plans, drafts, vaultEnv)}
}

// Discover returns sorted Markdown plan paths; absent plan roots are empty, other I/O errors are reported.
func (d Discovery) Discover(includeDrafts bool) ([]string, error) {
	roots := []string{d.Paths.Plans}
	if includeDrafts {
		roots = append(roots, d.Paths.Drafts)
	}
	found := map[string]bool{}
	for _, root := range roots {
		err := discoverRoot(root, found)
		if err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(found))
	for path := range found {
		out = append(out, path)
	}
	sort.Strings(out)
	return out, nil
}

const (
	draftsDirName   = "drafts"
	handoffsDirName = "handoffs"
)

var skippedDirs = map[string]bool{draftsDirName: true, handoffsDirName: true}

func discoverRoot(root string, found map[string]bool) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == root {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ArchiveDirName || (path != root && skippedDirs[entry.Name()]) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".md") && entry.Name() != "README.md" {
			found[path] = true
		}
		return nil
	})
}

// Ready delegates to workflow.OrderDAG so authored dependencies, gates, and ownership overlap share one scheduler.
func Ready(doc PlanDoc) []Task {
	orders := make([]subagents.Order, len(doc.Tasks))
	states := make(map[ids.OrderKey]status.WorkStatus, len(doc.Tasks))
	byID := make(map[ids.OrderKey]Task, len(doc.Tasks))
	for i, task := range doc.Tasks {
		orders[i] = task.Order()
		states[task.ID] = NormalizeStatus(task.Status)
		byID[task.ID] = task
	}
	dag, err := workflow.NewOrderDAG(orders)
	if err != nil {
		return readyFallback(doc)
	}
	readyOrders := dag.ReadyOrders(states, doc.Gates)
	out := make([]Task, 0, len(readyOrders))
	for _, ord := range readyOrders {
		if task, ok := byID[ord.Key]; ok {
			out = append(out, task)
		}
	}
	return out
}

func readyFallback(doc PlanDoc) []Task {
	done := map[ids.OrderKey]bool{}
	for _, task := range doc.Tasks {
		done[task.ID] = NormalizeStatus(task.Status) == status.WorkPassed
	}
	var ready []Task
	for _, task := range doc.Tasks {
		if NormalizeStatus(task.Status) != status.WorkPending || task.Hold != "" || task.Manual || task.Inline {
			continue
		}
		if taskReady(task, done, doc.Gates) {
			ready = append(ready, task)
		}
	}
	return ready
}

func taskReady(t Task, done map[ids.OrderKey]bool, gates map[ids.GateKey]status.GateStatus) bool {
	for _, dep := range Dependencies(t) {
		if !done[dep] {
			return false
		}
	}
	for _, gate := range t.Gates {
		if gates[gate] != status.GateAnswered && gates[gate] != status.GateDropped {
			return false
		}
	}
	return true
}

// Dependencies are the tasks t waits on: its `after` list, then its `blocked_by` list.
func Dependencies(t Task) []ids.OrderKey {
	out := append([]ids.OrderKey(nil), t.After...)
	return append(out, t.BlockedBy...)
}

// Serialize projections in this process; the run owner coordinates cross-process plan edits.
var tickMu sync.Mutex

// Tick marks running when both strings are empty, canceled with a reason, otherwise done with a commit SHA.
func Tick(path, taskID, sha, strikeReason string) error {
	if err := validateMarks(sha, strikeReason); err != nil {
		return err
	}
	tickMu.Lock()
	defer tickMu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	doc, err := Parse(path, raw)
	if err != nil {
		return err
	}
	newline := "\n"
	if strings.Contains(string(raw), "\r\n") {
		newline = "\r\n"
	}
	lines := strings.Split(unix(string(raw)), "\n")
	lines, err = projectTask(doc, lines, taskID, sha, strikeReason)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, []byte(strings.Join(lines, newline)), info.Mode().Perm())
}

func validateMarks(sha, strikeReason string) error {
	if strings.ContainsAny(sha+strikeReason, "\r\n") {
		return errors.New("tick: marks must fit on one line")
	}
	if sha != "" && strikeReason != "" {
		return errors.New("tick: choose a SHA or a cancellation reason")
	}
	if sha != "" && !trailingSHA.MatchString(" ("+sha+")") {
		return errors.New("tick: invalid commit SHA")
	}
	return nil
}

func projectTask(doc PlanDoc, lines []string, taskID, sha, reason string) ([]string, error) {
	for _, t := range doc.Tasks {
		if string(t.ID) != taskID {
			continue
		}
		if !t.checkbox {
			return tickBlock(lines, t, sha, reason)
		}
		lines[t.Line-1] = tickLine(lines[t.Line-1], sha, reason)
		return lines, nil
	}
	return nil, fmt.Errorf("tick: task %q not found", taskID)
}

func tickLine(line, sha, reason string) string {
	m := checkbox.FindStringSubmatch(line)
	body := strings.ReplaceAll(m[4], " — IN_PROGRESS", "")
	if start := strings.Index(body, "~~"); start >= 0 {
		if end := strings.LastIndex(body, "~~"); end > start {
			body = body[start+2 : end]
		}
	}
	body = strings.TrimSpace(trailingSHA.ReplaceAllString(body, ""))
	switch {
	case reason != "":
		return m[1] + "x" + m[3] + "~~" + body + "~~ (" + reason + ")"
	case sha != "":
		return m[1] + "x" + m[3] + body + " (" + sha + ")"
	default:
		return m[1] + " " + m[3] + body + " — IN_PROGRESS"
	}
}

func tickBlock(lines []string, t Task, sha, reason string) ([]string, error) {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Join(lines[t.blockStart:t.blockEnd-1], "\n")), &node); err != nil {
		return nil, err
	}
	for _, n := range taskNodes(&node, false) {
		var candidate Task
		if err := n.Decode(&candidate); err != nil {
			return nil, err
		}
		if candidate.ID != t.ID {
			continue
		}
		value := "running"
		if sha != "" {
			value = "passed"
		}
		if reason != "" {
			value = "canceled"
		}
		setField(n, "status", value)
		setField(n, "sha", sha)
		setField(n, "reason", reason)
	}
	raw, err := yaml.Marshal(&node)
	if err != nil {
		return nil, err
	}
	out := append([]string(nil), lines[:t.blockStart]...)
	out = append(out, strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")...)
	return append(out, lines[t.blockEnd-1:]...), nil
}

func setField(n *yaml.Node, key, value string) {
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			n.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
			return
		}
	}
	n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
}
