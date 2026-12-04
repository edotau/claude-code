// Package statusline implements the <50ms read-only statusline decoder, state reader, and renderer.
package statusline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// maxInputBytes bounds statusline stdin JSON payloads to 1 MiB.
const maxInputBytes = 1 << 20

// ModelInput carries the active model identifiers from Claude Code's statusline payload.
type ModelInput struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

// WorkspaceInput carries workspace directory paths from Claude Code's statusline payload.
type WorkspaceInput struct {
	CurrentDir string `json:"current_dir"`
	ProjectDir string `json:"project_dir,omitempty"`
}

// ContextWindowInput carries context window size and utilization from Claude Code's statusline payload.
type ContextWindowInput struct {
	ContextWindowSize int64   `json:"context_window_size"`
	UsedPercentage    float64 `json:"used_percentage"`
	TotalInputTokens  int64   `json:"total_input_tokens,omitempty"`
	TotalOutputTokens int64   `json:"total_output_tokens,omitempty"`
}

// CostInput carries optional session cost metrics from Claude Code's statusline payload.
type CostInput struct {
	TotalCostUSD    float64 `json:"total_cost_usd,omitempty"`
	TotalDurationMS int64   `json:"total_duration_ms,omitempty"`
}

// RateWindowInput is one rate-limit window; ResetsAt is a Unix time in seconds.
type RateWindowInput struct {
	UsedPercentage *float64 `json:"used_percentage"`
	ResetsAt       int64    `json:"resets_at"`
}

// RateLimitsInput carries the subscription rate-limit windows Claude Code reports.
type RateLimitsInput struct {
	SevenDay *RateWindowInput `json:"seven_day"`
}

// Input represents the decoded Claude Code statusline JSON read from standard input.
type Input struct {
	SessionID      string             `json:"session_id,omitempty"`
	CWD            string             `json:"cwd,omitempty"`
	TranscriptPath string             `json:"transcript_path,omitempty"`
	Model          ModelInput         `json:"model"`
	Workspace      WorkspaceInput     `json:"workspace"`
	ContextWindow  ContextWindowInput `json:"context_window"`
	Cost           CostInput          `json:"cost,omitempty"`
	RateLimits     RateLimitsInput    `json:"rate_limits"`
}

// DecodeInput reads and unmarshals a Claude Code statusline JSON payload from r.
func DecodeInput(r io.Reader) (Input, error) {
	if r == nil {
		return Input{}, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxInputBytes))
	if err != nil {
		return Input{}, fmt.Errorf("statusline: read input: %w", err)
	}
	return ParseInput(raw)
}

// ParseInput decodes raw statusline JSON bytes; empty input returns a zero Input without error.
func ParseInput(raw []byte) (Input, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Input{}, nil
	}
	var in Input
	if err := json.Unmarshal(trimmed, &in); err != nil {
		return Input{}, fmt.Errorf("statusline: decode input json: %w", err)
	}
	return in, nil
}

// ModelLabel returns the preferred display label for the active model.
func (in Input) ModelLabel() string {
	if name := strings.TrimSpace(in.Model.DisplayName); name != "" {
		return name
	}
	if id := strings.TrimSpace(in.Model.ID); id != "" {
		return id
	}
	return "unknown"
}

// WorkspaceBasename returns the basename of the current workspace directory.
func (in Input) WorkspaceBasename() string {
	dir := strings.TrimSpace(in.Workspace.CurrentDir)
	if dir == "" {
		dir = strings.TrimSpace(in.Workspace.ProjectDir)
	}
	if dir == "" {
		return ""
	}
	cleaned := filepath.Clean(dir)
	base := filepath.Base(cleaned)
	if base == "." || base == string(filepath.Separator) {
		return cleaned
	}
	return base
}

// Context converts the input's context_window metrics into a core meter.Context value.
func (in Input) Context() meter.Context {
	used := max(in.ContextWindow.TotalInputTokens+in.ContextWindow.TotalOutputTokens, 0)
	win := max(in.ContextWindow.ContextWindowSize, 0)
	ctx := meter.Context{
		Model:        in.ModelLabel(),
		WindowTokens: win,
		UsedTokens:   used,
		OutputTokens: max(in.ContextWindow.TotalOutputTokens, 0),
		UpdatedAt:    time.Now().UTC(),
	}
	pct := in.ContextWindow.UsedPercentage
	if pct <= 0 {
		pct = ctx.ComputePct()
	} else if used == 0 && win > 0 {
		ctx.UsedTokens = int64(pct * float64(win) / 100)
	}
	ctx.Pct = min(max(pct, 0), 100)
	return ctx
}
