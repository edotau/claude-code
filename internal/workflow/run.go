package workflow

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type InspectReport struct {
	Schema   int                `json:"schema"`
	Name     string             `json:"name"`
	Dir      string             `json:"dir,omitempty"`
	Schedule *skilldoc.Schedule `json:"schedule,omitempty"`
	Stages   []StageInspect     `json:"stages"`
	Missing  []string           `json:"missing_builtins,omitempty"`
	Notes    []string           `json:"notes,omitempty"` // informational; inspect still exits 0
}

type StageInspect struct {
	Key        string   `json:"key"`
	Kind       string   `json:"kind"`
	Use        string   `json:"use,omitempty"`
	Needs      []string `json:"needs,omitempty"`
	Registered bool     `json:"registered"`
}

func WriteInspect(w io.Writer, rep InspectReport) {
	fmt.Fprintf(w, "%s (%d stages)\n", rep.Name, len(rep.Stages))
	if rep.Schedule != nil && !rep.Schedule.IsZero() {
		fmt.Fprintf(w, "schedule: %s\n", rep.Schedule.Summary())
	}
	for _, st := range rep.Stages {
		mark := ""
		if st.Kind == string(skilldoc.StageBuiltin) {
			if st.Registered {
				mark = " [ok]"
			} else {
				mark = " [missing]"
			}
		}
		fmt.Fprintf(w, "  %-16s %-8s %s%s\n", st.Key, st.Kind, st.Use, mark)
	}
	for _, n := range rep.Notes {
		fmt.Fprintf(w, "note: %s\n", n)
	}
}

type RunOpts struct {
	Workdir        string
	AgentsDir      string
	AgentType      string
	PoolProfile    string
	Concurrency    int
	MaxDepth       int
	MaxIter        int
	Until          string
	Format         string
	Timeout        time.Duration
	TextOnly       bool
	AutoMemory     bool
	BufferSize     int
	FlushInterval  time.Duration
	Session        string
	ParallelPolicy string
}

func ApplyLoopOverrides(doc *skilldoc.Doc, opts RunOpts) *skilldoc.Doc {
	cp := *doc
	cp.Front.Loop.Until = append([]string(nil), doc.Front.Loop.Until...)
	if opts.MaxIter > 0 {
		cp.Front.Loop.MaxIter = opts.MaxIter
	}
	if u := strings.TrimSpace(opts.Until); u != "" {
		cp.Front.Loop.Until = append(cp.Front.Loop.Until, u)
		if opts.MaxIter == 0 && cp.Front.Loop.MaxIter < 2 {
			cp.Front.Loop.MaxIter = 3
		}
	}
	return &cp
}

// ApplyLoopVars applies CLI loop overrides and, when --max-iter is unset, mode=converge or explicit rounds vars.
func ApplyLoopVars(doc *skilldoc.Doc, vars Vars, opts RunOpts) *skilldoc.Doc {
	cp := ApplyLoopOverrides(doc, opts)
	if opts.MaxIter > 0 || doc == nil {
		return cp
	}
	if strings.EqualFold(loopInputString(doc, vars, "mode"), "converge") {
		capIter := loopInputInt(doc, vars, "max_converge_rounds", 8)
		if capIter < 2 {
			capIter = 8
		}
		cp.Front.Loop.MaxIter = capIter
		return cp
	}
	if _, explicit := vars["rounds"]; explicit {
		if r := loopInputInt(doc, vars, "rounds", 0); r > 0 {
			cp.Front.Loop.MaxIter = r
		}
	}
	return cp
}

func loopInputString(doc *skilldoc.Doc, vars Vars, key string) string {
	if v, ok := vars[key].(string); ok {
		return strings.TrimSpace(v)
	}
	if spec, ok := doc.Front.Inputs[key]; ok {
		if v, ok := spec.Default.(string); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func loopInputInt(doc *skilldoc.Doc, vars Vars, key string, fallback int) int {
	if v, ok := vars[key]; ok {
		if n, parsed := asLoopInt(v); parsed {
			return n
		}
	}
	if spec, ok := doc.Front.Inputs[key]; ok {
		if n, parsed := asLoopInt(spec.Default); parsed {
			return n
		}
	}
	return fallback
}

func asLoopInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(n))
		return parsed, err == nil
	default:
		return 0, false
	}
}

func ResolveWorkdir(workdir string) string {
	if strings.TrimSpace(workdir) != "" {
		return workdir
	}
	if repo, err := paths.RepoRoot(""); err == nil {
		return repo
	}
	cwd, _ := os.Getwd()
	return cwd
}

func BuildStreamOpts(opts RunOpts) []StreamOption {
	var out []StreamOption
	if opts.BufferSize > 0 {
		out = append(out, WithBufferSize(opts.BufferSize))
	}
	if opts.FlushInterval > 0 {
		out = append(out, WithFlushInterval(opts.FlushInterval))
	}
	if opts.TextOnly {
		out = append(out, WithTextOnly())
	}
	if opts.Timeout > 0 {
		out = append(out, WithStreamTimeout(opts.Timeout))
	}
	return out
}

func PrintReport(w io.Writer, rep RunReport) {
	fmt.Fprintf(w, "workflow %s: %s (%d stages)\n", rep.Name, rep.Status, len(rep.Stages))
	for _, st := range rep.Stages {
		model := ""
		if st.Model != "" {
			model = " [" + st.Model + "]"
		}
		detail := ""
		if st.Error != "" {
			detail = " — " + st.Error
		}
		fmt.Fprintf(w, "  %-16s %s%s%s\n", st.Key, st.Status, model, detail)
	}
}

// LoadDoc resolves a skill directory, file path, or core Go workflow program by name.
func LoadDoc(target string) (*skilldoc.Doc, error) {
	return LoadDocWith(target)
}

// LoadDocWith resolves a filesystem skill target first, then falls back to extra and core Go workflow programs.
func LoadDocWith(target string, extra ...*skilldoc.Doc) (*skilldoc.Doc, error) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return nil, fmt.Errorf("workflow target is required")
	}
	if _, err := os.Stat(filepath.Join(trimmed, "SKILL.md")); err == nil {
		return skilldoc.ParseDir(trimmed)
	}
	if info, err := os.Stat(trimmed); err == nil && !info.IsDir() {
		raw, readErr := os.ReadFile(trimmed)
		if readErr != nil {
			return nil, readErr
		}
		doc := skilldoc.Parse(strings.TrimSuffix(filepath.Base(trimmed), filepath.Ext(trimmed)), raw)
		doc.Dir = filepath.Dir(trimmed)
		return doc, nil
	}
	skillDir := filepath.Join(paths.ConfigDir(), "skills", trimmed)
	if info, err := os.Stat(skillDir); err == nil && info.IsDir() {
		return skilldoc.ParseDir(skillDir)
	}
	if doc, ok := FindProgram(trimmed, extra...); ok {
		return doc, nil
	}
	return nil, fmt.Errorf("workflow skill or path %q not found", target)
}

func ParseVars(items []string) (Vars, error) {
	vars := Vars{}
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --var %q (want key=value)", item)
		}
		vars[k] = decodeVarValue(v)
	}
	return vars, nil
}

func decodeVarValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "true") {
		return true
	}
	if strings.EqualFold(trimmed, "false") {
		return false
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return n
	}
	if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
		var parsed any
		if json.Unmarshal([]byte(trimmed), &parsed) == nil {
			return parsed
		}
	}
	return raw
}

// RenderTree displays a RunReport as a timed visual span tree.
func RenderTree(w io.Writer, rep RunReport) {
	theme := ansi.ThemeFor(w)
	root := &ansi.SpanNode{
		Label: rep.Name, Kind: "workflow", Status: string(rep.Status), DurationMS: rep.DurationMS,
		Detail: fmt.Sprintf("%d stages", len(rep.Stages)),
	}
	for _, st := range rep.Stages {
		root.Children = append(root.Children, StageReportSpan(st))
	}
	ansi.RenderSpanTree(w, theme, []*ansi.SpanNode{root})
}

// StageReportSpan converts a workflow StageReport tree into an ANSI span node for visual rendering.
func StageReportSpan(st StageReport) *ansi.SpanNode {
	detail := string(st.Status)
	if st.Error != "" {
		detail = st.Error
	} else if st.Placeholder != "" {
		detail = st.Placeholder
	}
	if st.Model != "" {
		detail = st.Model + "  " + detail
	}
	node := &ansi.SpanNode{
		Label: st.Key, Kind: "stage", Status: string(st.Status), DurationMS: st.DurationMS, Detail: detail,
	}
	for _, w := range st.Workers {
		node.Children = append(node.Children, StageReportSpan(w))
	}
	if st.Included != nil {
		for _, sub := range st.Included.Stages {
			node.Children = append(node.Children, StageReportSpan(sub))
		}
	}
	return node
}

// ParallelPolicy controls whether a parallel workflow fails on any member error or keeps partial results.
type ParallelPolicy string

const (
	ParallelAllMustPass ParallelPolicy = "all"
	ParallelFailFast    ParallelPolicy = "fail_fast"
	ParallelBestEffort  ParallelPolicy = "best_effort"
)

// DocStep describes one Go-authored stage for Parallel or DAG builders.
type DocStep struct {
	Key        string
	Kind       skilldoc.StageKind
	Use        string
	Include    string
	Prose      string
	AgentType  string
	ReadOnly   bool
	Route      route.Overlay
	Timeout    time.Duration
	AutoMemory bool
	Uses       []string
	Handler    Handler
	Needs      []string
	When       string
	InputFrom  map[string]string
	OnFail     skilldoc.OnFail
}

// SubWorkflowStep creates a declarative include step referencing another workflow document.
func SubWorkflowStep(key, includePath string, needs ...string) DocStep {
	return DocStep{Key: key, Include: includePath, Needs: slices.Clone(needs)}
}

// AgentStep creates a declarative agent stage with an inline prompt.
func AgentStep(key, prose string, needs ...string) DocStep {
	return DocStep{Key: key, Kind: skilldoc.StageAgent, Prose: prose, ReadOnly: true, Needs: slices.Clone(needs)}
}

// Parallel builds a doc and handler map whose steps run concurrently under policy.
func Parallel(name string, policy ParallelPolicy, steps ...DocStep) (*skilldoc.Doc, map[string]Handler) {
	items := make([]DocStep, len(steps))
	copy(items, steps)
	if policy == ParallelBestEffort {
		for i := range items {
			if items[i].OnFail.Then == "" {
				items[i].OnFail = skilldoc.OnFail{Then: "placeholder", Text: "partial"}
			}
		}
	}
	doc, handlers := DAG(name, items...)
	doc.Front.Parallel = string(policy)
	return doc, handlers
}

// DAG builds a declarative skilldoc.Doc and matching handler map from Go-authored steps.
func DAG(name string, steps ...DocStep) (*skilldoc.Doc, map[string]Handler) {
	doc := &skilldoc.Doc{Name: name, Stages: make([]skilldoc.Stage, len(steps))}
	handlers := make(map[string]Handler, len(steps))
	for i, s := range steps {
		kind := s.Kind
		if kind == "" {
			kind = skilldoc.StageBuiltin
		}
		use := s.Use
		if use == "" && kind == skilldoc.StageBuiltin && s.Include == "" {
			use = s.Key
		}
		if s.Handler != nil && use != "" {
			handlers[use] = s.Handler
		}
		st := skilldoc.Stage{
			Key: s.Key, Kind: kind, Use: use, Include: s.Include, Prose: s.Prose,
			AgentType: s.AgentType,
			ReadOnly:  s.ReadOnly, Route: s.Route, Timeout: s.Timeout, AutoMemory: s.AutoMemory,
			Uses: slices.Clone(s.Uses), Needs: slices.Clone(s.Needs), When: s.When,
			InputFrom: maps.Clone(s.InputFrom), OnFail: s.OnFail,
		}
		if s.When != "" {
			if w, err := skilldoc.ParseWhen(s.When); err == nil {
				st.Cond = &w
			}
		}
		doc.Stages[i] = st
	}
	return doc, handlers
}
