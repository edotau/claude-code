package plan

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// TemplateFile is the plan template under the config directory; Scaffold and ShapeOf read their rules from it.
const TemplateFile = "docs/templates/plan.md"

// placeholder is a template slot the author fills: an angle token of two or more characters, or the date pattern.
var placeholder = regexp.MustCompile("<[A-Za-z][^<>\n]+>|YYYY-MM-DD")

// Meta names one new plan; Scaffold writes it into the template's frontmatter, title and paths.
type Meta struct {
	Slug     string
	Title    string
	Repo     string
	Snapshot string
	Created  time.Time
}

// ID is the dated plan id, YYYY-MM-DD-<slug>, which is also the draft's file name.
func (m Meta) ID() ids.PlanID {
	return ids.PlanID(m.Created.Format(time.DateOnly) + "-" + m.Slug)
}

// ReadTemplate reads the plan template of one config directory.
func ReadTemplate(configDir string) ([]byte, error) {
	src, err := os.ReadFile(filepath.Join(configDir, filepath.FromSlash(TemplateFile)))
	if err != nil {
		return nil, fmt.Errorf("read plan template: %w", err)
	}
	return src, nil
}

// Scaffold fills the template's identity slots for one plan; every other placeholder stays for the author.
func Scaffold(template []byte, m Meta) ([]byte, error) {
	id, title := m.ID(), strings.TrimSpace(m.Title)
	if !id.IsValid() {
		return nil, fmt.Errorf("plan slug %q: want lowercase words joined by hyphens", m.Slug)
	}
	if title == "" || strings.ContainsAny(title, "\r\n") {
		return nil, errors.New("plan title: want one non-empty line")
	}
	// The dated id is listed before its parts, so one pass fills it whole and never half-replaces it.
	pairs := []string{"YYYY-MM-DD-<slug>", string(id), "YYYY-MM-DD", m.Created.Format(time.DateOnly),
		"<slug>", m.Slug, "<Title of the change>", title}
	if m.Snapshot != "" {
		pairs = append(pairs, "<git-sha>", m.Snapshot)
	}
	if m.Repo != "" {
		pairs = append(pairs, "<repo name>", m.Repo)
	}
	text := strings.NewReplacer(pairs...).Replace(unix(string(template)))
	_, body, has := textx.SplitFrontmatter(text)
	if !has {
		return nil, errors.New("plan template: no frontmatter")
	}
	head := strings.Split(text[:len(text)-len(body)], "\n")
	for i, line := range head {
		switch key, _, _ := strings.Cut(line, ":"); {
		case key == "title":
			head[i] = "title: " + yamlScalar(title)
		case key == "repo" && m.Repo != "":
			head[i] = "repo: " + yamlScalar(m.Repo)
		}
	}
	return []byte(strings.Join(head, "\n") + body), nil
}

// yamlScalar writes s as one YAML line, quoted only when plain text would change its meaning.
func yamlScalar(s string) string {
	out, err := yaml.Marshal(s)
	if line := strings.TrimSpace(string(out)); err == nil && !strings.Contains(line, "\n") {
		return line
	}
	return strconv.Quote(s)
}

// Create writes a new draft and never replaces one: created is false when path already holds a file.
func Create(path string, text []byte) (created bool, err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = file.Write(text)
	return err == nil, errors.Join(err, file.Close())
}

// Shape is what the template fixes for every plan: frontmatter keys, sections and the lines an author must replace.
type Shape struct {
	Front    []string // frontmatter keys, in template order
	Required []string // level-2 sections every plan carries
	Optional []string // level-2 sections the template marks "(when ...)"
	holders  map[string]struct{}
}

// ShapeOf reads the plan contract from the template text, so a template edit changes the check with no code change.
func ShapeOf(template []byte) (Shape, error) {
	text := unix(string(template))
	fm, _, has := textx.SplitFrontmatter(text)
	if !has {
		return Shape{}, errors.New("plan template: no frontmatter")
	}
	var front yaml.Node
	if err := yaml.Unmarshal([]byte(fm), &front); err != nil {
		return Shape{}, fmt.Errorf("plan template frontmatter: %w", err)
	}
	shape := Shape{holders: map[string]struct{}{}}
	if len(front.Content) > 0 && front.Content[0].Kind == yaml.MappingNode {
		for i := 0; i+1 < len(front.Content[0].Content); i += 2 {
			shape.Front = append(shape.Front, front.Content[0].Content[i].Value)
		}
	}
	lines := strings.Split(text, "\n")
	walk(strings.SplitSeq(text, "\n"), func(n int, line string, fenced bool) {
		trimmed := strings.TrimSpace(line)
		if name, optional, ok := section(line, fenced); ok && optional {
			shape.Optional = append(shape.Optional, name)
		} else if ok {
			shape.Required = append(shape.Required, name)
		}
		// A table header names its columns with tokens and is kept as written, so it is not a placeholder.
		header := n+1 < len(lines) && tableRule(lines[n+1])
		if placeholder.MatchString(trimmed) && !header {
			shape.holders[trimmed] = struct{}{}
		}
	})
	return shape, nil
}

// section reads a level-2 heading outside a fence; a "(when ...)" note marks the section optional.
func section(line string, fenced bool) (name string, optional, ok bool) {
	rest, found := strings.CutPrefix(line, "## ")
	if !found || fenced {
		return "", false, false
	}
	name, _, optional = strings.Cut(strings.TrimSpace(rest), " (when ")
	return name, optional, true
}

// tableRule reports the dashes row under a Markdown table header.
func tableRule(line string) bool {
	line = strings.TrimSpace(line)
	return strings.HasPrefix(line, "|") && strings.Contains(line, "-") && strings.Trim(line, "|-: ") == ""
}

// walk visits every line with its 0-based number and whether a fenced block holds it; fence lines count as held.
func walk(lines iter.Seq[string], visit func(n int, line string, fenced bool)) {
	marker, n := "", 0
	for line := range lines {
		m, rest := fence(strings.TrimSpace(line))
		switch {
		case marker == "" && m != "":
			marker = m
			visit(n, line, true)
		case marker != "" && len(m) >= len(marker) && m[0] == marker[0] && rest == "":
			marker = ""
			visit(n, line, true)
		default:
			visit(n, line, marker != "")
		}
		n++
	}
}

// ReportSchema versions Report, the output of the plan.check builtin and of `plan check --format json`.
const ReportSchema = 1

// contextSection is the template section the first stage fills; Parse reads Decisions and Tasks by their lines.
const contextSection = "Context"

// Stage is where a draft stands in the plan workflow; Check derives it from the file alone, so it never drifts.
type Stage string

// Plan workflow stages, in order.
const (
	StageContext Stage = "context"
	StageDecide  Stage = "decide"
	StageTasks   Stage = "tasks"
	StageReady   Stage = "ready"
)

// Next says what the author does at s.
func (s Stage) Next() string {
	switch s {
	case StageContext:
		return "fill ## Context: goal, out of scope, target-shape rows with evidence, DECISION and Rejected lines"
	case StageDecide:
		return "approval stop 1: the owner answers each open decision (tick it, or strike it) before task detail"
	case StageTasks:
		return "write phases and task blocks, then clear every finding listed"
	}
	return "hand the draft back; it files under its dated name"
}

// Report is the deterministic verdict on one draft: its stage, what is open and each finding with its line.
type Report struct {
	Schema   int               `json:"schema"`
	Path     string            `json:"path"`
	ID       ids.PlanID        `json:"id"`
	Stage    Stage             `json:"stage"`
	Ready    bool              `json:"ready"`
	Next     string            `json:"next"`
	Tasks    int               `json:"tasks"`
	Open     []ids.GateKey     `json:"open_decisions"`
	Findings []analyze.Finding `json:"findings"`
}

type checker struct {
	shape    Shape
	path     string
	seen     map[string]bool
	context  bool
	tracked  map[string]struct{}
	findings []analyze.Finding
}

func (c *checker) add(line int, rule string, sev status.Severity, msg string) {
	c.findings = append(c.findings, analyze.Finding{File: c.path, Line: line, Rule: rule, Severity: sev, Message: msg})
}

// Check reads src once against the template's shape; it reports and never fails, a broken plan is a finding.
func Check(shape Shape, path string, src []byte) Report {
	return CheckTracked(shape, path, src, nil)
}

// CheckTracked is Check with the repository's tracked files; nil falls back to treating a leading bin/ as untracked.
func CheckTracked(shape Shape, path string, src []byte, tracked map[string]struct{}) Report {
	raw := unix(string(src))
	c := &checker{shape: shape, path: path, seen: map[string]bool{}, tracked: tracked}
	c.front(raw)
	doc, err := Parse(path, src)
	if err != nil {
		c.add(1, "plan-parse", status.SeverityHigh, err.Error())
	}
	c.identity(doc)
	c.lines(raw)
	for _, name := range shape.Required {
		if !c.seen[name] {
			c.add(0, "plan-section", status.SeverityMedium, "missing section ## "+name)
		}
	}
	c.tasks(doc)
	slices.SortStableFunc(c.findings, func(a, b analyze.Finding) int { return cmp.Compare(a.Line, b.Line) })
	rep := Report{Schema: ReportSchema, Path: path, ID: doc.ID, Tasks: len(doc.Tasks), Open: openGates(doc),
		Findings: c.findings}
	switch {
	case c.context || !c.seen[contextSection]:
		rep.Stage = StageContext
	case len(rep.Open) > 0:
		rep.Stage = StageDecide
	case len(rep.Findings) > 0:
		rep.Stage = StageTasks
	default:
		rep.Stage = StageReady
	}
	rep.Ready, rep.Next = rep.Stage == StageReady, rep.Stage.Next()
	return rep
}

func (c *checker) front(raw string) {
	fm, _, has := textx.SplitFrontmatter(raw)
	keys := map[string]yaml.Node{}
	if !has || yaml.Unmarshal([]byte(fm), &keys) != nil {
		c.add(1, "plan-front", status.SeverityMedium, "no YAML frontmatter the template's keys can be read from")
		return
	}
	for _, key := range c.shape.Front {
		if _, ok := keys[key]; !ok {
			c.add(1, "plan-front", status.SeverityMedium, "frontmatter lacks "+key)
		}
	}
}

func (c *checker) identity(doc PlanDoc) {
	if !doc.ID.IsValid() {
		c.add(1, "plan-id", status.SeverityMedium, fmt.Sprintf("id %q is not YYYY-MM-DD-<slug>", doc.ID))
		return
	}
	if name := stem(c.path); name.IsValid() && name != doc.ID {
		c.add(1, "plan-id", status.SeverityMedium, fmt.Sprintf("id %q differs from the file name %q", doc.ID, name))
	}
}

// lines records the sections present and every template line left as the template wrote it.
func (c *checker) lines(raw string) {
	current := ""
	walk(strings.SplitSeq(raw, "\n"), func(n int, line string, fenced bool) {
		if name, _, ok := section(line, fenced); ok {
			current, c.seen[name] = name, true
		}
		trimmed := strings.TrimSpace(line)
		if _, left := c.shape.holders[trimmed]; !left {
			return
		}
		c.context = c.context || current == contextSection
		c.add(n+1, "plan-placeholder", status.SeverityMedium, "template placeholder left: "+textx.Truncate(trimmed, 60))
	})
}

func (c *checker) tasks(doc PlanDoc) {
	if len(doc.Tasks) == 0 {
		c.add(0, "plan-task", status.SeverityMedium, "no task lines; each is `- [ ] <id> — <title>` with a yaml block")
		return
	}
	byID := make(map[ids.OrderKey]Task, len(doc.Tasks))
	for _, t := range doc.Tasks {
		byID[t.ID] = t
	}
	audit := completed(doc.Tasks)
	for _, t := range doc.Tasks {
		st := NormalizeStatus(t.Status)
		active := st == status.WorkPending || st == status.WorkRunning
		if active || (audit && st != status.WorkCanceled) {
			c.verifyPaths(t)
		}
		if !active {
			continue
		}
		if !t.Manual && len(t.Owns) == 0 {
			c.add(t.Line, "plan-task", status.SeverityMedium, fmt.Sprintf("task %s has no owns, so it cannot be ticked", t.ID))
		}
		if !t.Manual && t.Verify == "" {
			c.add(t.Line, "plan-task", status.SeverityMedium, fmt.Sprintf("task %s has no verify command", t.ID))
		}
		for _, gate := range t.Gates {
			if _, ok := doc.Gates[gate]; !ok {
				c.add(t.Line, "plan-gate", status.SeverityMedium, fmt.Sprintf("task %s gates on %s, which no decision line declares", t.ID, gate))
			}
		}
		for _, dep := range Dependencies(t) {
			if d, ok := byID[dep]; ok && parked(d) {
				c.add(t.Line, "plan-after", status.SeverityMedium, fmt.Sprintf("task %s waits on %s, which is canceled, held or manual", t.ID, dep))
			}
		}
	}
}

// completed reports a plan whose every task is passed or canceled, with at least one passed.
func completed(tasks []Task) bool {
	passed := false
	for _, t := range tasks {
		switch NormalizeStatus(t.Status) {
		case status.WorkPassed:
			passed = true
		case status.WorkCanceled:
		default:
			return false
		}
	}
	return passed
}

// verifyPaths reports each command in a task's verify that a lane worktree lacks: a relative path that is untracked.
func (c *checker) verifyPaths(t Task) {
	seen := map[string]bool{}
	for _, word := range verifyWords(t.Verify) {
		if seen[word] || !c.untracked(word) {
			continue
		}
		seen[word] = true
		c.add(t.Line, "plan-task", status.SeverityLow, fmt.Sprintf(
			"task %s verify runs %s, which lane worktrees do not have (untracked); call it by name on PATH", t.ID, word))
	}
}

// untracked reports a relative command path that git does not track; without a tracked set only bin/ counts.
func (c *checker) untracked(word string) bool {
	if !strings.Contains(word, "/") || path.IsAbs(word) || strings.ContainsAny(word[:1], "~$") {
		return false
	}
	rel := path.Clean(word)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	if c.tracked == nil {
		return rel == "bin" || strings.HasPrefix(rel, "bin/")
	}
	_, ok := c.tracked[rel]
	return !ok
}

// verifyWords is the first command word of each &&, ||, ; or | segment of verify, past leading KEY=VALUE words.
func verifyWords(verify string) []string {
	r := strings.NewReplacer("&&", ";", "||", ";", "|", ";", "\n", ";")
	var words []string
	for seg := range strings.SplitSeq(r.Replace(verify), ";") {
		for _, f := range strings.Fields(seg) {
			if name, _, ok := strings.Cut(f, "="); ok && isName(name) {
				continue
			}
			words = append(words, strings.Trim(f, "\"'"))
			break
		}
	}
	return words
}

func isName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// parked reports a task no dispatch will finish: canceled, held or manual, and not already done.
func parked(t Task) bool {
	st := NormalizeStatus(t.Status)
	return st != status.WorkPassed && (st == status.WorkCanceled || t.Hold != "" || t.Manual)
}

// openGates lists the unanswered decisions in number order, so two runs print the same line.
func openGates(doc PlanDoc) []ids.GateKey {
	open := []ids.GateKey{}
	for key, st := range doc.Gates {
		if st == status.GateOpen {
			open = append(open, key)
		}
	}
	slices.SortFunc(open, func(a, b ids.GateKey) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b))
	})
	return open
}
