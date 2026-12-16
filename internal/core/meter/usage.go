package meter

import (
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/status"
)

// Usage is the one token-count value: a single call, a hop, a dispatch or any roll-up of them.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_creation_tokens,omitempty"`
	ReasoningTokens  int64 `json:"reasoning_tokens,omitempty"`
	Requests         int64 `json:"calls,omitempty"`
}

// Add returns the field-wise sum of u and other; neither operand changes.
func (u Usage) Add(other Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + other.InputTokens,
		OutputTokens:     u.OutputTokens + other.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + other.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + other.CacheWriteTokens,
		ReasoningTokens:  u.ReasoningTokens + other.ReasoningTokens,
		Requests:         u.Requests + other.Requests,
	}
}

// Sub returns what u counts beyond other, never below zero, for a source that reports a total after its parts.
func (u Usage) Sub(other Usage) Usage {
	return Usage{
		InputTokens:      max(0, u.InputTokens-other.InputTokens),
		OutputTokens:     max(0, u.OutputTokens-other.OutputTokens),
		CacheReadTokens:  max(0, u.CacheReadTokens-other.CacheReadTokens),
		CacheWriteTokens: max(0, u.CacheWriteTokens-other.CacheWriteTokens),
		ReasoningTokens:  max(0, u.ReasoningTokens-other.ReasoningTokens),
		Requests:         max(0, u.Requests-other.Requests),
	}
}

// TotalTokens is input + cache write + cache read + output; reasoning is part of output and never added again.
func (u Usage) TotalTokens() int64 {
	return u.InputTokens + u.CacheWriteTokens + u.CacheReadTokens + u.OutputTokens
}

// IsZero reports that no tokens and no requests were counted.
func (u Usage) IsZero() bool { return u == Usage{} }

// Source says who observed a usage row.
type Source string

// Usage sources.
const (
	SourceProxy      Source = "proxy"
	SourceTranscript Source = "transcript"
	SourceWire       Source = "wire"
	SourceEstimate   Source = "estimate"
)

// Valid reports one of the four sources.
func (s Source) Valid() bool {
	switch s {
	case SourceProxy, SourceTranscript, SourceWire, SourceEstimate:
		return true
	}
	return false
}

// TrySummary is one upstream attempt behind a proxy row (C12: the per-call log lives on the ledger row).
type TrySummary struct {
	Hop          int              `json:"hop"`
	Provider     string           `json:"provider"`
	Profile      string           `json:"profile,omitempty"`
	Model        string           `json:"model"`
	Wire         string           `json:"wire,omitempty"`
	StatusCode   int              `json:"status_code,omitempty"`
	FirstTokenMS int64            `json:"first_token_ms,omitempty"`
	DurationMS   int64            `json:"duration_ms,omitempty"`
	ErrorKind    status.ErrorKind `json:"error_kind,omitempty"`
	Error        string           `json:"error,omitempty"`
}

// Failed reports that the attempt ended with an error kind or an error text.
func (t TrySummary) Failed() bool { return t.ErrorKind != "" || t.Error != "" }

// UsageRow is the one persisted usage record: one observed unit of usage in the ledger.
type UsageRow struct {
	Schema       int            `json:"schema"`
	ID           string         `json:"id"`
	Timestamp    time.Time      `json:"at"`
	Source       Source         `json:"source"`
	Agent        string         `json:"agent,omitempty"`
	AgentType    string         `json:"agent_type,omitempty"`
	Provider     string         `json:"provider"`
	Profile      string         `json:"profile"`
	Model        string         `json:"model"`
	Billing      Billing        `json:"billing"`
	Usage        Usage          `json:"usage"`
	Spend        Spend          `json:"spend"`
	Run          ids.RunID      `json:"run,omitempty"`
	Dispatch     ids.DispatchID `json:"dispatch,omitempty"`
	Try          int            `json:"try,omitempty"`
	SessionID    string         `json:"session,omitempty"`
	FirstTokenMS int64          `json:"first_token_ms,omitempty"`
	DurationMS   int64          `json:"total_ms,omitempty"`
	Tries        []TrySummary   `json:"tries,omitempty"`
	Losses       []loss.Loss    `json:"losses,omitempty"`
}
