package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"go.yaml.in/yaml/v4"
)

// ToolNameCheckPlans is the registered FunctionTool name for report-only plan naming, index, and DAG task checks.
const ToolNameCheckPlans = "analyze.check_plans"

// CheckPlansTool adapts CheckPlans to capability.FunctionTool.
type CheckPlansTool struct{}

// NewCheckPlansTool constructs the analyze.check_plans FunctionTool.
func NewCheckPlansTool() CheckPlansTool { return CheckPlansTool{} }

func (CheckPlansTool) Name() string { return ToolNameCheckPlans }

func (CheckPlansTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameCheckPlans,
		Description: "run report-only plan naming, README index, and task DAG checks",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (CheckPlansTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root":      map[string]any{"type": "string", "description": "repository root directory"},
			"plans_dir": map[string]any{"type": "string", "description": "plans directory (default: plans)"},
		},
	}
}

func (CheckPlansTool) Call(_ context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Root     string `json:"root"`
		PlansDir string `json:"plans_dir"`
	}
	if len(args) > 0 {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: ToolNameCheckPlans, Message: "encode args: " + err.Error(), Inner: err}
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: ToolNameCheckPlans, Message: "decode args: " + err.Error(), Inner: err}
		}
	}
	findings, err := CheckPlans(in.Root, in.PlansDir)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameCheckPlans, Message: err.Error(), Inner: err}
	}
	if findings == nil {
		findings = []analyze.Finding{}
	}
	raw, err := json.Marshal(map[string]any{"count": len(findings), "findings": findings})
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameCheckPlans, Message: "encode findings: " + err.Error(), Inner: err}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameCheckPlans, Message: "decode findings: " + err.Error(), Inner: err}
	}
	return out, nil
}

// planName is the rulings.md naming pattern; the date part is additionally checked as a real calendar date.
var planName = regexp.MustCompile(`^20[0-9]{2}-[0-9]{2}-[0-9]{2}-[a-z0-9-]+\.md$`)

// CheckPlans is report-only: findings never become an error; only filesystem failures return one.
func CheckPlans(repoRoot, plansDir string) ([]analyze.Finding, error) {
	dir := resolvePlansDir(repoRoot, plansDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read plans directory: %w", err)
	}
	findings := []analyze.Finding{}
	index, err := readPlanIndex(dir, &findings)
	if err != nil {
		return findings, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == "README.md" || filepath.Ext(name) != ".md" {
			continue
		}
		file := filepath.Join(dir, name)
		if !validPlanName(name) {
			findings = append(findings, analyze.Diagnostic(file, 0, "plan-name",
				"expected YYYY-MM-DD-<lowercase-hyphenated-slug>.md"))
		}
		if _, ok := index[name]; !ok {
			findings = append(findings, analyze.Diagnostic(file, 0, "plan-index-unlisted", "file is missing from README.md index"))
		}
		local, err := checkPlanFile(file)
		findings = append(findings, local...)
		if err != nil {
			return findings, err
		}
	}
	return relativeFindings(repoRoot, findings), nil
}

func resolvePlansDir(repoRoot, plansDir string) string {
	if plansDir == "" {
		plansDir = "plans"
	}
	if !filepath.IsAbs(plansDir) && repoRoot != "" {
		plansDir = filepath.Join(repoRoot, plansDir)
	}
	return filepath.Clean(plansDir)
}

func checkPlanFile(file string) ([]analyze.Finding, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read plan %q: %w", file, err)
	}
	text := string(data)
	findings, err := analyze.CheckMarkdownText(file, text)
	if err != nil {
		return findings, err
	}
	return append(findings, checkPlanTasks(file, text)...), nil
}

// relativeFindings shortens paths under repoRoot so reports read the same from any checkout.
func relativeFindings(repoRoot string, findings []analyze.Finding) []analyze.Finding {
	if repoRoot == "" {
		return findings
	}
	for i := range findings {
		if findings[i].File == "" {
			continue
		}
		rel, err := filepath.Rel(repoRoot, findings[i].File)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			findings[i].File = filepath.ToSlash(rel)
		}
	}
	return findings
}

func validPlanName(name string) bool {
	if !planName.MatchString(name) {
		return false
	}
	_, err := time.Parse("2006-01-02", name[:len("2006-01-02")])
	return err == nil
}

func readPlanIndex(dir string, findings *[]analyze.Finding) (map[string]int, error) {
	file := filepath.Join(dir, "README.md")
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		*findings = append(*findings, analyze.Diagnostic(file, 0, "plan-index-missing", "plan index does not exist"))
		return map[string]int{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read plan index: %w", err)
	}
	index := planIndexRows(string(data))
	names := make([]string, 0, len(index))
	for name := range index {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		info, err := os.Stat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) || err == nil && info.IsDir() {
			*findings = append(*findings, analyze.Diagnostic(file, index[name], "plan-index-stale",
				fmt.Sprintf("indexed file %q does not exist", name)))
		} else if err != nil {
			return index, fmt.Errorf("inspect indexed plan %q: %w", name, err)
		}
	}
	return index, nil
}

// planIndexRows collects index entries from Markdown links and bare table-cell names that stay inside the folder.
func planIndexRows(text string) map[string]int {
	index := make(map[string]int)
	var fence textx.FenceTracker
	for i, line := range strings.Split(text, "\n") {
		if fence.Consume(line) {
			continue
		}
		for _, target := range indexTargets(line) {
			if name, ok := indexedPlan(target); ok {
				if _, seen := index[name]; !seen {
					index[name] = i + 1
				}
			}
		}
	}
	return index
}

func indexTargets(line string) []string {
	targets := analyze.MarkdownLinks(line)
	if !strings.Contains(line, "|") {
		return targets
	}
	for cell := range strings.SplitSeq(strings.Trim(strings.TrimSpace(line), "|"), "|") {
		if len(analyze.MarkdownLinks(cell)) == 0 {
			targets = append(targets, strings.Trim(strings.TrimSpace(cell), "`"))
		}
	}
	return targets
}

func indexedPlan(target string) (string, bool) {
	path, local, err := analyze.RelativeLinkPath(target)
	if err != nil || !local || filepath.Ext(path) != ".md" {
		return "", false
	}
	name := filepath.Clean(path)
	return name, filepath.Dir(name) == "." && name != "README.md"
}

type planReference struct {
	id   string
	line int
}

type planTask struct {
	id    string
	line  int
	after []planReference
	gates []planReference
}

type planDocument struct {
	file     string
	tasks    []planTask
	gates    map[string]bool
	findings []analyze.Finding
}

var planCheckbox = regexp.MustCompile(`^\s*[-*+]\s+\[[ xX~!-]\]\s+([A-Za-z0-9][A-Za-z0-9.-]*)(?:\s|$)`)

func checkPlanTasks(file, text string) []analyze.Finding {
	src := strings.TrimPrefix(text, "\ufeff")
	lines := strings.Split(src, "\n")
	doc := planDocument{file: file, gates: make(map[string]bool)}
	fm, body, hasFM, unclosed := textx.InspectFrontmatter(src)
	end := 0
	if unclosed {
		doc.add(1, "plan-frontmatter", "YAML frontmatter is not closed")
		end = len(lines)
	} else if hasFM {
		doc.readYAML(fm, 2, -1)
		end = strings.Count(src[:len(src)-len(body)], "\n")
	}
	doc.readBlocks(lines, end)
	doc.checkReferences()
	return doc.findings
}

func (d *planDocument) add(line int, rule, message string) {
	d.findings = append(d.findings, analyze.Diagnostic(d.file, line, rule, message))
}

func (d *planDocument) readBlocks(lines []string, start int) {
	var fence textx.FenceTracker
	owner, bodyStart := -1, 0
	for i := start; i < len(lines); i++ {
		line := lines[i]
		previous := fence
		if fence.Consume(line) {
			if !previous.Open() {
				bodyStart = i + 1
			} else if !fence.Open() && yamlFence(previous.Info()) {
				d.readYAML(strings.Join(lines[bodyStart:i], "\n"), bodyStart+1, owner)
			}
			continue
		}
		if match := planCheckbox.FindStringSubmatch(line); match != nil {
			owner = d.checkbox(match[1], i+1)
		} else if strings.HasPrefix(strings.TrimSpace(line), "#") {
			owner = -1
		}
	}
	if fence.Open() && yamlFence(fence.Info()) {
		d.add(bodyStart, "plan-yaml", "YAML code block is not closed")
	}
}

func yamlFence(info string) bool {
	fields := strings.Fields(strings.ToLower(info))
	return len(fields) > 0 && (fields[0] == "yaml" || fields[0] == "yml")
}

func (d *planDocument) checkbox(id string, line int) int {
	if ids.GateKey(id).IsValid() {
		d.gates[id] = true
		return -1
	}
	if !ids.OrderKey(id).IsValid() {
		return -1
	}
	d.tasks = append(d.tasks, planTask{id: id, line: line})
	return len(d.tasks) - 1
}

func (d *planDocument) readYAML(text string, firstLine, owner int) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(text), &root); err != nil {
		d.add(firstLine, "plan-yaml", fmt.Sprintf("invalid YAML: %v", err))
		return
	}
	if len(root.Content) == 0 {
		return
	}
	node := root.Content[0]
	if owner >= 0 {
		d.taskAttributes(&d.tasks[owner], node, firstLine)
		return
	}
	if tasks := yamlField(node, "tasks", "orders"); tasks != nil {
		d.taskList(tasks, firstLine)
	} else if node.Kind == yaml.SequenceNode && looksLikeTasks(node) {
		d.taskList(node, firstLine)
	} else if yamlField(node, "id", "key") != nil && yamlField(node, "title", "owns", "after", "gates") != nil {
		d.taskEntry(node, "", firstLine)
		return
	}
	if gates := yamlField(node, "gates", "decisions"); gates != nil {
		d.gateList(gates)
	}
}

func looksLikeTasks(node *yaml.Node) bool {
	for _, item := range node.Content {
		if yamlField(item, "id", "key") != nil {
			return true
		}
	}
	return false
}

func yamlField(node *yaml.Node, keys ...string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if slices.Contains(keys, node.Content[i].Value) {
			return node.Content[i+1]
		}
	}
	return nil
}

func (d *planDocument) taskList(node *yaml.Node, firstLine int) {
	switch node.Kind {
	case yaml.SequenceNode:
		for _, task := range node.Content {
			d.taskEntry(task, "", firstLine)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			d.taskEntry(node.Content[i+1], node.Content[i].Value, firstLine)
		}
	default:
		d.add(firstLine+node.Line-1, "plan-yaml", "tasks must be a sequence or mapping")
	}
}

func (d *planDocument) taskEntry(node *yaml.Node, id string, firstLine int) {
	line := firstLine + node.Line - 1
	if key := yamlField(node, "id", "key"); key != nil && key.Kind == yaml.ScalarNode {
		id = key.Value
		line = firstLine + key.Line - 1
	}
	if id == "" {
		d.add(line, "plan-task-id", "task has no id or key")
		return
	}
	task := planTask{id: id, line: line}
	d.taskAttributes(&task, node, firstLine)
	d.tasks = append(d.tasks, task)
}

func (d *planDocument) taskAttributes(task *planTask, node *yaml.Node, firstLine int) {
	if node.Kind != yaml.MappingNode {
		d.add(firstLine+node.Line-1, "plan-yaml", "task attributes must be a mapping")
		return
	}
	task.after = append(task.after, d.references(yamlField(node, "after"), firstLine)...)
	task.gates = append(task.gates, d.references(yamlField(node, "gates"), firstLine)...)
}

func (d *planDocument) references(node *yaml.Node, firstLine int) []planReference {
	if node == nil || node.Tag == "!!null" {
		return nil
	}
	items := []*yaml.Node{node}
	if node.Kind == yaml.SequenceNode {
		items = node.Content
	}
	var refs []planReference
	for _, item := range items {
		line := firstLine + item.Line - 1
		if item.Kind != yaml.ScalarNode || item.Value == "" {
			d.add(line, "plan-yaml", "dependency references must be nonempty scalar IDs")
			continue
		}
		refs = append(refs, planReference{id: item.Value, line: line})
	}
	return refs
}

func (d *planDocument) gateList(node *yaml.Node) {
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			d.gates[node.Content[i].Value] = true
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if key := yamlField(item, "id", "key"); key != nil {
				d.gates[key.Value] = true
			} else if item.Kind == yaml.ScalarNode {
				d.gates[item.Value] = true
			}
		}
	}
}

func (d *planDocument) checkReferences() {
	ids := make(map[string]int)
	for _, task := range d.tasks {
		if prior, exists := ids[task.id]; exists {
			d.add(task.line, "plan-task-duplicate", fmt.Sprintf("duplicate task ID %q (first at line %d)", task.id, prior))
		} else {
			ids[task.id] = task.line
		}
	}
	for _, task := range d.tasks {
		for _, ref := range task.after {
			if _, exists := ids[ref.id]; !exists {
				d.add(ref.line, "plan-after", fmt.Sprintf("task %q references unknown task %q", task.id, ref.id))
			}
		}
		for _, ref := range task.gates {
			if !d.gates[ref.id] {
				d.add(ref.line, "plan-gates", fmt.Sprintf("task %q references unknown gate %q", task.id, ref.id))
			}
		}
	}
}
