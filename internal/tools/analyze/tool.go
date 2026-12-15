package analyze

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
)

const (
	// ToolNameCheckMarkdown runs report-only Markdown link and frontmatter checks.
	ToolNameCheckMarkdown = "analyze.check_markdown"
	// ToolNameBench runs language-agnostic benchmarks, compares deltas, and checks convergence.
	ToolNameBench = "analyze.bench"
	// ToolNameVerify runs build, vet, test, and benchmark regression checks.
	ToolNameVerify        = "analyze.verify"
	ToolNameScanComments  = "analyze.scan_comments"
	ToolNameCheckComments = "analyze.check_comments"
)

// CheckMarkdownTool adapts CheckMarkdown to capability.FunctionTool.
type CheckMarkdownTool struct{}

// NewCheckMarkdownTool constructs the analyze.check_markdown FunctionTool.
func NewCheckMarkdownTool() CheckMarkdownTool { return CheckMarkdownTool{} }

func (CheckMarkdownTool) Name() string { return ToolNameCheckMarkdown }

func (CheckMarkdownTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameCheckMarkdown,
		Description: "run report-only Markdown frontmatter, link, and mdsmith checks",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (CheckMarkdownTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root":        map[string]any{"type": "string", "description": "repository root directory"},
			"paths":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"mdsmith_bin": map[string]any{"type": "string", "description": "optional path to mdsmith binary"},
		},
	}
}

func (CheckMarkdownTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Root       string   `json:"root"`
		Paths      []string `json:"paths"`
		MdsmithBin string   `json:"mdsmith_bin"`
	}
	if err := decodeAnalyzeArgs(ToolNameCheckMarkdown, args, &in); err != nil {
		return nil, err
	}
	findings, err := CheckMarkdown(ctx, in.Root, in.Paths, in.MdsmithBin)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameCheckMarkdown, Message: err.Error(), Inner: err}
	}
	return encodeAnalyzeFindings(ToolNameCheckMarkdown, findings)
}

// BenchTool adapts RunBench to capability.FunctionTool; probe reads host load around each measurement.
type BenchTool struct{ probe HostProbe }

// NewBenchTool constructs the analyze.bench FunctionTool; a nil probe never marks a run contended.
func NewBenchTool(probe HostProbe) BenchTool { return BenchTool{probe: probe} }

func (BenchTool) Name() string { return ToolNameBench }

func (BenchTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameBench,
		Description: "run benchmarks (Go or custom command), compare against baselines, and detect convergence",
		Access:      capability.AccessRead,
	}
}

func (BenchTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root":                  map[string]any{"type": "string", "description": "repository root directory"},
			"lang":                  map[string]any{"type": "string", "description": "auto|go|typescript|python|rust|command"},
			"targets":               map[string]any{"description": "target packages/paths (string or array)"},
			"filter":                map[string]any{"type": "string", "description": "benchmark name filter/regex"},
			"benchtime":             map[string]any{"type": "string", "description": "per-benchmark duration (e.g. 200ms)"},
			"bench_cmd":             map[string]any{"type": "string", "description": "optional custom benchmark command for any language"},
			"count":                 map[string]any{"type": "integer", "description": "repetitions per benchmark"},
			"short":                 map[string]any{"type": "boolean", "description": "skip long soak benchmarks"},
			"delta_bps":             map[string]any{"type": "integer", "description": "convergence band in basis points (150 = +/-1.5%)"},
			"max_regress_bps":       map[string]any{"type": "integer", "description": "max tolerated regression in basis points"},
			"track_tokens":          map[string]any{"type": "boolean", "description": "track tokens/op and gate token regressions"},
			"max_token_regress_bps": map[string]any{"type": "integer", "description": "max tolerated token regression in basis points"},
			"profile":               map[string]any{"type": "string", "description": "profiling mode: off|auto|deep|ai"},
			"save":                  map[string]any{"type": "boolean", "description": "persist snapshot under state/benchmarks/"},
			"timeout":               map[string]any{"type": "string", "description": "Go duration per go test or test-binary call"},
			"build_base":            map[string]any{"type": "boolean", "description": "compile pre-edit test binaries, take one hotspot sample"},
			"changed_files":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "overrides git-derived changes"},
			"quiesce_wait":          map[string]any{"type": "string", "description": "Go duration bounding the wait for an idle host"},
			"persist_metrics":       map[string]any{"type": "array", "description": "BenchMetric rows to save instead of measuring"},
		},
	}
}

// benchArgs is the decoded analyze.bench argument object.
type benchArgs struct {
	Root               string        `json:"root"`
	StateDir           string        `json:"state_dir"`
	Suite              string        `json:"suite"`
	Lang               string        `json:"lang"`
	Targets            stringOrSlice `json:"targets"`
	Pkgs               stringOrSlice `json:"pkgs"`
	Filter             string        `json:"filter"`
	Bench              string        `json:"bench"`
	BenchTime          string        `json:"benchtime"`
	BenchCmd           string        `json:"bench_cmd"`
	Count              int           `json:"count"`
	Short              *bool         `json:"short"`
	CompareLatest      bool          `json:"compare_latest"`
	Save               bool          `json:"save"`
	DeltaBPS           int           `json:"delta_bps"`
	MaxRegressBPS      int           `json:"max_regress_bps"`
	TrackTokens        bool          `json:"track_tokens"`
	MaxTokenRegressBPS int           `json:"max_token_regress_bps"`
	Profile            string        `json:"profile"`
	BaselineMetrics    []BenchMetric `json:"baseline_metrics"`
	Timeout            string        `json:"timeout"`
	BuildBase          bool          `json:"build_base"`
	ChangedFiles       []string      `json:"changed_files"`
	QuiesceWait        string        `json:"quiesce_wait"`
	PersistMetrics     []BenchMetric `json:"persist_metrics"`
}

func (t BenchTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in benchArgs
	if err := decodeAnalyzeArgs(ToolNameBench, args, &in); err != nil {
		return nil, err
	}
	timeout, err := parseToolDuration(ToolNameBench, "timeout", in.Timeout)
	if err != nil {
		return nil, err
	}
	wait, err := parseToolDuration(ToolNameBench, "quiesce_wait", in.QuiesceWait)
	if err != nil {
		return nil, err
	}
	short := in.Short == nil || *in.Short
	targets := append(append([]string(nil), in.Targets...), in.Pkgs...)
	rep, err := RunBench(ctx, BenchOptions{
		Root: in.Root, StateDir: in.StateDir, Suite: in.Suite, Lang: BenchLang(in.Lang),
		Targets: targets, Filter: cmp.Or(in.Filter, in.Bench), BenchTime: in.BenchTime, BenchCmd: in.BenchCmd,
		Count: in.Count, Short: short, CompareLatest: in.CompareLatest,
		Save: in.Save, DeltaBPS: in.DeltaBPS, MaxRegressBPS: in.MaxRegressBPS,
		TrackTokens: in.TrackTokens, MaxTokenRegressBPS: in.MaxTokenRegressBPS, Profile: in.Profile,
		BaselineMetrics: in.BaselineMetrics, Timeout: timeout, BuildBase: in.BuildBase, ChangedFiles: in.ChangedFiles,
		QuiesceWait: wait, PersistMetrics: in.PersistMetrics, Probe: t.probe,
	})
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameBench, Message: err.Error(), Inner: err}
	}
	return encodeAnalyzeStruct(ToolNameBench, rep)
}

func parseToolDuration(tool, key, raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: key + ": " + err.Error(), Inner: err}
	}
	return d, nil
}

// VerifyTool adapts RunVerify to capability.FunctionTool.
type VerifyTool struct{}

// NewVerifyTool constructs the analyze.verify FunctionTool.
func NewVerifyTool() VerifyTool { return VerifyTool{} }

func (VerifyTool) Name() string { return ToolNameVerify }

func (VerifyTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameVerify,
		Description: "run build, vet, test, and benchmark regression verification checks",
		Access:      capability.AccessRead,
	}
}

func (VerifyTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root":             map[string]any{"type": "string", "description": "repository root directory"},
			"lang":             map[string]any{"type": "string", "description": "auto|go|typescript|python|rust|command"},
			"targets":          map[string]any{"description": "target packages/paths (string or array)"},
			"verify_cmd":       map[string]any{"type": "string", "description": "optional custom verification command"},
			"race":             map[string]any{"type": "boolean", "description": "enable race detector when supported"},
			"short":            map[string]any{"type": "boolean", "description": "pass -short to test runner"},
			"bench_regressed":  map[string]any{"type": "boolean", "description": "whether benchmark comparison regressed"},
			"allow_regression": map[string]any{"type": "boolean", "description": "allow passing despite benchmark regression"},
			"timeout":          map[string]any{"type": "string", "description": "Go duration for the go test call (default 8m)"},
		},
	}
}

func (VerifyTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		Root            string        `json:"root"`
		Lang            string        `json:"lang"`
		Targets         stringOrSlice `json:"targets"`
		Pkgs            stringOrSlice `json:"pkgs"`
		VerifyCmd       string        `json:"verify_cmd"`
		Race            *bool         `json:"race"`
		Short           *bool         `json:"short"`
		BenchRegressed  bool          `json:"bench_regressed"`
		AllowRegression bool          `json:"allow_regression"`
		Timeout         string        `json:"timeout"`
	}
	if err := decodeAnalyzeArgs(ToolNameVerify, args, &in); err != nil {
		return nil, err
	}
	timeout, err := parseToolDuration(ToolNameVerify, "timeout", in.Timeout)
	if err != nil {
		return nil, err
	}
	race, short := true, true
	if in.Race != nil {
		race = *in.Race
	}
	if in.Short != nil {
		short = *in.Short
	}
	targets := append([]string(nil), in.Targets...)
	targets = append(targets, in.Pkgs...)
	rep, err := RunVerify(ctx, VerifyOptions{
		Root: in.Root, Lang: BenchLang(in.Lang), Targets: targets, VerifyCmd: in.VerifyCmd,
		Race: race, Short: short, BenchRegressed: in.BenchRegressed, AllowRegression: in.AllowRegression,
		Timeout: timeout,
	})
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameVerify, Message: err.Error(), Inner: err}
	}
	return encodeAnalyzeStruct(ToolNameVerify, rep)
}

// ScanCommentsTool adapts ScanComments to capability.FunctionTool.
type ScanCommentsTool struct{}

// NewScanCommentsTool constructs the analyze.scan_comments FunctionTool.
func NewScanCommentsTool() ScanCommentsTool { return ScanCommentsTool{} }

func (ScanCommentsTool) Name() string { return ToolNameScanComments }

func (ScanCommentsTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameScanComments,
		Description: "scan source files for comments, docstrings, and declaration-only compliance",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (ScanCommentsTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root":  map[string]any{"type": "string", "description": "repository root directory"},
			"paths": map[string]any{"description": "target files or directories (string or array)"},
		},
	}
}

func (ScanCommentsTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	return callCommentScanTool(ctx, ToolNameScanComments, args, false)
}

// CheckCommentsTool adapts CheckComments to capability.FunctionTool.
type CheckCommentsTool struct{}

// NewCheckCommentsTool constructs the analyze.check_comments FunctionTool.
func NewCheckCommentsTool() CheckCommentsTool { return CheckCommentsTool{} }

func (CheckCommentsTool) Name() string { return ToolNameCheckComments }

func (CheckCommentsTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameCheckComments,
		Description: "check source files for comment and docstring policy violations",
		Access:      capability.AccessRead,
		Idempotent:  true,
	}
}

func (CheckCommentsTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root":  map[string]any{"type": "string", "description": "repository root directory"},
			"paths": map[string]any{"description": "target files or directories (string or array)"},
		},
	}
}

func (CheckCommentsTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	return callCommentScanTool(ctx, ToolNameCheckComments, args, true)
}

func callCommentScanTool(ctx context.Context, tool string, args map[string]any, violationsOnly bool) (map[string]any, error) {
	var in struct {
		Root  string        `json:"root"`
		Paths stringOrSlice `json:"paths"`
	}
	if err := decodeAnalyzeArgs(tool, args, &in); err != nil {
		return nil, err
	}
	opts := CommentScanOptions{Root: in.Root, Paths: in.Paths}
	var (
		rep CommentScanReport
		err error
	)
	if violationsOnly {
		rep, err = CheckComments(ctx, opts)
	} else {
		rep, err = ScanComments(ctx, opts)
	}
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: err.Error(), Inner: err}
	}
	return encodeAnalyzeStruct(tool, rep)
}

type stringOrSlice []string

func (s *stringOrSlice) UnmarshalJSON(data []byte) error {
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*s = arr
		return nil
	}
	var one string
	if err := json.Unmarshal(data, &one); err != nil {
		return err
	}
	if one != "" {
		*s = []string{one}
	}
	return nil
}

func decodeAnalyzeArgs(tool string, args map[string]any, dst any) error {
	if len(args) == 0 {
		return nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "encode args", Inner: err}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "decode args", Inner: err}
	}
	return nil
}

func encodeAnalyzeFindings(tool string, findings []Finding) (map[string]any, error) {
	if findings == nil {
		findings = []Finding{}
	}
	return encodeAnalyzeStruct(tool, map[string]any{"count": len(findings), "findings": findings})
}

func encodeAnalyzeStruct(tool string, val any) (map[string]any, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "encode output", Inner: err}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "decode output", Inner: err}
	}
	return out, nil
}
