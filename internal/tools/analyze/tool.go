package analyze

import (
	"context"
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/capability"
)

const (
	// ToolNameCheckMarkdown runs report-only Markdown link and frontmatter checks.
	ToolNameCheckMarkdown = "analyze.check_markdown"
	// ToolNameCheckPlans runs report-only plan naming, index, and DAG task checks.
	ToolNameCheckPlans = "analyze.check_plans"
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
	if err := decodeAnalyzeArgs(ToolNameCheckPlans, args, &in); err != nil {
		return nil, err
	}
	findings, err := CheckPlans(in.Root, in.PlansDir)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: ToolNameCheckPlans, Message: err.Error(), Inner: err}
	}
	return encodeAnalyzeFindings(ToolNameCheckPlans, findings)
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
	raw, err := json.Marshal(map[string]any{"count": len(findings), "findings": findings})
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "encode findings", Inner: err}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "decode findings", Inner: err}
	}
	return out, nil
}
