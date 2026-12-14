// Package statusline implements the <50ms read-only statusline decoder, state reader, and renderer.
package statusline

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/provider/routing/models"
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
	// Copilot reports live context use in current_context_* while its total_* counters stay cumulative.
	CurrentContextTokens      int64       `json:"current_context_tokens,omitempty"`
	CurrentContextUsedPercent float64     `json:"current_context_used_percentage,omitempty"`
	CurrentUsage              *UsageInput `json:"current_usage,omitempty"`
}

// UsageInput is the last API call's token usage that Claude Code reports under context_window.current_usage.
type UsageInput struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

// PromptTokens is the context the last request carried: uncached, cache-written and cache-read input.
func (u UsageInput) PromptTokens() int64 {
	return max(u.InputTokens, 0) + max(u.CacheCreationInputTokens, 0) + max(u.CacheReadInputTokens, 0)
}

// ContextTokens is the live conversation fill after the last response: prompt input plus the assistant's reply.
func (u UsageInput) ContextTokens() int64 {
	return u.PromptTokens() + max(u.OutputTokens, 0)
}

// CostInput carries optional session cost metrics from Claude Code or Antigravity statusline payloads.
type CostInput struct {
	TotalCostUSD    float64 `json:"total_cost_usd,omitempty"`
	TotalUSD        float64 `json:"total_usd,omitempty"`
	TotalDurationMS int64   `json:"total_duration_ms,omitempty"`
}

// EffectiveUSD returns the session cost in USD across Claude Code (total_cost_usd) and Antigravity (total_usd).
func (c CostInput) EffectiveUSD() float64 {
	if c.TotalCostUSD > 0 {
		return c.TotalCostUSD
	}
	return c.TotalUSD
}

// QuotaBucketInput carries one Antigravity quota bucket from statusLine stdin JSON.
type QuotaBucketInput struct {
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time,omitempty"`
	ResetInSeconds    *int64   `json:"reset_in_seconds,omitempty"`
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

// Input represents the decoded Claude Code or Antigravity statusline JSON read from standard input.
type Input struct {
	SessionID      string                      `json:"session_id,omitempty"`
	CWD            string                      `json:"cwd,omitempty"`
	TranscriptPath string                      `json:"transcript_path,omitempty"`
	Model          ModelInput                  `json:"model"`
	Workspace      WorkspaceInput              `json:"workspace"`
	ContextWindow  ContextWindowInput          `json:"context_window"`
	Cost           CostInput                   `json:"cost"`
	RateLimits     RateLimitsInput             `json:"rate_limits"`
	Quota          map[string]QuotaBucketInput `json:"quota,omitempty"`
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
	if in.RateLimits.SevenDay == nil && len(in.Quota) > 0 {
		in.RateLimits.SevenDay = quotaToRateWindow(in.Quota, time.Now())
	}
	// Copilot reports live usage under current_context_* while its total_* counters stay cumulative.
	if cw := &in.ContextWindow; cw.CurrentContextTokens > 0 {
		if cw.UsedPercentage <= 0 && cw.CurrentContextUsedPercent > 0 {
			cw.UsedPercentage = cw.CurrentContextUsedPercent
		}
	}
	return in, nil
}

// quotaToRateWindow maps Antigravity's most-constrained quota bucket onto RateLimits.SevenDay.
func quotaToRateWindow(quota map[string]QuotaBucketInput, now time.Time) *RateWindowInput {
	var best *RateWindowInput
	bestUsed := -1.0
	for _, key := range slices.Sorted(maps.Keys(quota)) {
		b := quota[key]
		if b.RemainingFraction == nil {
			continue
		}
		used := min(max((1-*b.RemainingFraction)*100, 0), 100)
		if best != nil && used <= bestUsed {
			continue
		}
		bestUsed = used
		val := used
		var resetsAt int64
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(b.ResetTime)); err == nil {
			resetsAt = t.Unix()
		} else if b.ResetInSeconds != nil && *b.ResetInSeconds > 0 {
			resetsAt = now.Unix() + *b.ResetInSeconds
		}
		best = &RateWindowInput{UsedPercentage: &val, ResetsAt: resetsAt}
	}
	return best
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
	cw := in.ContextWindow
	win := max(cw.ContextWindowSize, 0)
	if win <= 0 {
		win = int64(models.DefaultContextWindow(cmp.Or(in.Model.ID, in.Model.DisplayName)))
	}
	ctx := meter.Context{
		Model:        in.ModelLabel(),
		WindowTokens: win,
		OutputTokens: max(cw.TotalOutputTokens, 0),
		UpdatedAt:    time.Now().UTC(),
	}
	if cw.CurrentContextTokens > 0 {
		ctx.UsedTokens = cw.CurrentContextTokens
		if win > 0 {
			ctx.Pct = ctx.ComputePct()
		} else {
			ctx.Pct = min(max(cw.UsedPercentage, 0), 100)
		}
		return ctx
	}
	// Claude Code's used_percentage is relative to autoCompactWindow, not the model window; rebase on live tokens.
	if u := cw.CurrentUsage; u != nil {
		ctx.UsedTokens = u.ContextTokens()
		if win > 0 && ctx.UsedTokens > 0 {
			ctx.Pct = ctx.ComputePct()
			return ctx
		}
		if cw.UsedPercentage <= 0 {
			return ctx
		}
	}
	used := max(cw.TotalInputTokens+cw.TotalOutputTokens, 0)
	pct := cw.UsedPercentage
	if pct > 0 && win > 0 && (used == 0 || used > win) {
		used = int64(pct * float64(win) / 100)
	}
	ctx.UsedTokens = used
	if pct <= 0 {
		pct = ctx.ComputePct()
	}
	ctx.Pct = min(max(pct, 0), 100)
	return ctx
}
