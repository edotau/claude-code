package usageimport

import (
	"context"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// ClaudeNormalizer imports Claude Code project transcript JSONL files.
type ClaudeNormalizer struct {
	RootDir          string
	SessionIndexPath string
}

// NewClaudeNormalizer constructs a ClaudeNormalizer rooted at the default Claude config directory.
func NewClaudeNormalizer() *ClaudeNormalizer {
	return &ClaudeNormalizer{}
}

// Name returns the canonical normalizer identifier.
func (n *ClaudeNormalizer) Name() string { return "claude" }

// Discover locates Claude Code transcript JSONL files under <ClaudeDir>/projects.
func (n *ClaudeNormalizer) Discover(ctx context.Context) ([]string, error) {
	root := n.RootDir
	if root == "" {
		root = filepath.Join(paths.ClaudeDir(), "projects")
	}
	return discoverFiles(ctx, []string{root}, func(_ string, d fs.DirEntry) bool {
		return strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl")
	})
}

// ParseFile incrementally parses a Claude Code transcript JSONL file from fromOffset.
func (n *ClaudeNormalizer) ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	sessions := LoadSessionIndex(n.SessionIndexPath)
	byID := make(map[string]int)
	var deduped []meter.UsageRow
	res, err := parseJSONLFile(ctx, path, fromOffset, false, func(lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
		row, ok, malformed := n.parseLine(path, lineOffset, line)
		if malformed || !ok {
			return nil, false, malformed
		}
		sessions.Apply(&row)
		if idx, exists := byID[row.ID]; exists {
			deduped[idx] = row
		} else {
			byID[row.ID] = len(deduped)
			deduped = append(deduped, row)
		}
		return nil, true, false
	})
	res.Rows = deduped
	return res, err
}

type claudeLine struct {
	Type         string         `json:"type"`
	UUID         string         `json:"uuid"`
	SessionID    string         `json:"sessionId"`
	SessionIDAlt string         `json:"session_id"`
	Timestamp    any            `json:"timestamp"`
	Model        string         `json:"model"`
	TotalCostUSD usd            `json:"total_cost_usd"`
	CostUSD      usd            `json:"costUSD"`
	DurationMS   int64          `json:"duration_ms"`
	Message      *claudeMessage `json:"message"`
	Usage        *claudeUsage   `json:"usage"`
}

type claudeMessage struct {
	ID    string       `json:"id"`
	Role  string       `json:"role"`
	Model string       `json:"model"`
	Usage *claudeUsage `json:"usage"`
}

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadTokens          int64 `json:"cache_read_tokens"`
	CacheCreationTokens      int64 `json:"cache_creation_tokens"`
	ReasoningTokens          int64 `json:"reasoning_tokens"`
}

func (n *ClaudeNormalizer) parseLine(path string, lineOffset int64, line []byte) (meter.UsageRow, bool, bool) {
	var rec claudeLine
	if err := json.Unmarshal(line, &rec); err != nil {
		return meter.UsageRow{}, false, true
	}
	u, model, msgID, ok := extractClaudeUsage(&rec)
	if !ok {
		return meter.UsageRow{}, false, false
	}
	return buildClaudeRow(n.Name(), path, lineOffset, &rec, u, model, msgID), true, false
}

func extractClaudeUsage(rec *claudeLine) (meter.Usage, string, string, bool) {
	rawUsage := rec.Usage
	var model, msgID string
	if rec.Message != nil {
		if rec.Message.Role != "" && rec.Message.Role != "assistant" {
			return meter.Usage{}, "", "", false
		}
		if rec.Message.Usage != nil {
			rawUsage = rec.Message.Usage
		}
		model = rec.Message.Model
		msgID = strings.TrimSpace(rec.Message.ID)
	}
	if rawUsage == nil {
		return meter.Usage{}, "", "", false
	}
	if model == "" {
		model = rec.Model
	}
	if strings.TrimSpace(model) == "<synthetic>" || isProxiedWorkspaceModel(model) {
		return meter.Usage{}, "", "", false
	}
	u := meter.Usage{
		InputTokens:      rawUsage.InputTokens,
		OutputTokens:     rawUsage.OutputTokens,
		CacheReadTokens:  max(rawUsage.CacheReadInputTokens, rawUsage.CacheReadTokens),
		CacheWriteTokens: max(rawUsage.CacheCreationInputTokens, rawUsage.CacheCreationTokens),
		ReasoningTokens:  rawUsage.ReasoningTokens,
		Requests:         1,
	}
	if u.TotalTokens() <= 0 {
		return meter.Usage{}, "", "", false
	}
	return u, cleanModel(model), msgID, true
}

func buildClaudeRow(
	normName, path string,
	lineOffset int64,
	rec *claudeLine,
	u meter.Usage,
	model, msgID string,
) meter.UsageRow {
	key := msgID
	if key == "" {
		key = strings.TrimSpace(rec.UUID)
	}
	if key == "" {
		key = strconv.FormatInt(lineOffset, 10)
	}
	sessionID := strings.TrimSpace(rec.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(rec.SessionIDAlt)
	}
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	cost := rec.TotalCostUSD
	if cost == 0 {
		cost = rec.CostUSD
	}
	micros := meter.MicroUSD(cost)
	billing := meter.BillingSubscription
	var spend meter.Spend
	if micros > 0 {
		spend = meter.Spend{ShadowMicros: micros, Billing: billing}
	}
	return meter.UsageRow{
		Schema:     SchemaVersion,
		ID:         rowID(normName, path, key),
		Timestamp:  parseTimestamp(rec.Timestamp, time.Now().UTC()),
		Source:     meter.SourceTranscript,
		Agent:      "claude",
		Provider:   "anthropic",
		Profile:    "claude",
		Model:      model,
		Billing:    billing,
		Usage:      u,
		Spend:      spend,
		SessionID:  sessionID,
		DurationMS: rec.DurationMS,
	}
}
