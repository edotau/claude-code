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

// CodexNormalizer imports OpenAI Codex CLI session JSONL transcripts.
type CodexNormalizer struct {
	RootDir string
}

// NewCodexNormalizer constructs a CodexNormalizer rooted at the default Codex home directory.
func NewCodexNormalizer() *CodexNormalizer {
	return &CodexNormalizer{}
}

// Name returns the canonical normalizer identifier.
func (n *CodexNormalizer) Name() string { return "codex" }

// Discover locates Codex session JSONL files under <CodexHome>/sessions.
func (n *CodexNormalizer) Discover(ctx context.Context) ([]string, error) {
	root := n.RootDir
	if root == "" {
		root = filepath.Join(paths.CodexHome(), "sessions")
	}
	return discoverFiles(ctx, []string{root}, func(_ string, d fs.DirEntry) bool {
		return strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl")
	})
}

// ParseFile replays earlier lines for state and reports only rows at or after fromOffset.
func (n *CodexNormalizer) ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	state := &codexFileState{
		sessionID: strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
	}
	return parseJSONLFile(ctx, path, fromOffset, true, func(lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
		row, ok, malformed := n.parseLine(path, lineOffset, line, state)
		if malformed || !ok {
			return nil, false, malformed
		}
		return []meter.UsageRow{row}, true, false
	})
}

type codexFileState struct {
	model     string
	sessionID string
	prevTotal codexTokenCounts
	hasPrev   bool
}

type codexLine struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Timestamp any             `json:"timestamp"`
	Model     string          `json:"model"`
	SessionID string          `json:"session_id"`
	Payload   *codexPayload   `json:"payload"`
	Response  *codexResponse  `json:"response"`
	Info      *codexTokenInfo `json:"info"`
	Usage     *codexRawUsage  `json:"usage"`
	codexTokenCounts
}

type codexPayload struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Model     string          `json:"model"`
	SessionID string          `json:"session_id"`
	Info      *codexTokenInfo `json:"info"`
	Usage     *codexRawUsage  `json:"usage"`
	Response  *codexResponse  `json:"response"`
	codexTokenCounts
}

type codexResponse struct {
	ID    string         `json:"id"`
	Model string         `json:"model"`
	Usage *codexRawUsage `json:"usage"`
}

type codexTokenInfo struct {
	TotalTokenUsage *codexTokenCounts `json:"total_token_usage"`
	LastTokenUsage  *codexTokenCounts `json:"last_token_usage"`
}

type codexTokenCounts struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheReadInputTokens  int64 `json:"cache_read_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	ReasoningTokens       int64 `json:"reasoning_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

type codexRawUsage struct {
	codexTokenCounts
	InputDetails  *codexInputDetails  `json:"input_tokens_details"`
	OutputDetails *codexOutputDetails `json:"output_tokens_details"`
}

type codexInputDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

type codexOutputDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

func (n *CodexNormalizer) parseLine(
	path string,
	lineOffset int64,
	line []byte,
	state *codexFileState,
) (meter.UsageRow, bool, bool) {
	var rec codexLine
	if err := json.Unmarshal(line, &rec); err != nil {
		return meter.UsageRow{}, false, true
	}
	updateCodexState(&rec, state)
	counts, msgID, ok := extractCodexCounts(&rec, state)
	if !ok || isProxiedWorkspaceModel(state.model) {
		return meter.UsageRow{}, false, false
	}
	u := normalizeCodexUsage(counts)
	if u.TotalTokens() <= 0 {
		return meter.UsageRow{}, false, false
	}
	key := strings.TrimSpace(msgID)
	if key == "" {
		key = strconv.FormatInt(lineOffset, 10)
	}
	return meter.UsageRow{
		Schema:    SchemaVersion,
		ID:        rowID(n.Name(), path, key),
		Timestamp: parseTimestamp(rec.Timestamp, time.Now().UTC()),
		Source:    meter.SourceTranscript,
		Agent:     "codex",
		Provider:  "openai",
		Profile:   "codex",
		Model:     cleanModel(state.model),
		Billing:   meter.BillingSubscription,
		Usage:     u,
		SessionID: state.sessionID,
	}, true, false
}

func updateCodexState(rec *codexLine, state *codexFileState) {
	if m := cleanModel(rec.Model); m != "" {
		state.model = m
	}
	if s := strings.TrimSpace(rec.SessionID); s != "" {
		state.sessionID = s
	}
	if rec.Payload != nil {
		if m := cleanModel(rec.Payload.Model); m != "" {
			state.model = m
		}
		if s := strings.TrimSpace(rec.Payload.SessionID); s != "" {
			state.sessionID = s
		}
		if rec.Payload.Type == "session_meta" && strings.TrimSpace(rec.Payload.ID) != "" {
			state.sessionID = strings.TrimSpace(rec.Payload.ID)
		}
	}
	if rec.Response != nil {
		if m := cleanModel(rec.Response.Model); m != "" {
			state.model = m
		}
	}
}

// extractCodexCounts ignores token_usage_record lines: newer Codex writes one beside every call's token_count event.
func extractCodexCounts(rec *codexLine, state *codexFileState) (codexTokenCounts, string, bool) {
	if rec.Type == "token_usage_record" {
		return codexTokenCounts{}, "", false
	}
	info := rec.Info
	if info == nil && rec.Payload != nil {
		info = rec.Payload.Info
	}
	if info != nil {
		return extractFromTokenInfo(info, rec.ID, state)
	}
	resp := rec.Response
	if resp == nil && rec.Payload != nil {
		resp = rec.Payload.Response
	}
	if resp != nil && resp.Usage != nil {
		if m := cleanModel(resp.Model); m != "" {
			state.model = m
		}
		return flattenCodexRawUsage(resp.Usage), resp.ID, true
	}
	if rec.Usage != nil {
		return flattenCodexRawUsage(rec.Usage), rec.ID, true
	}
	if rec.Payload != nil && rec.Payload.Usage != nil {
		return flattenCodexRawUsage(rec.Payload.Usage), rec.Payload.ID, true
	}
	if rec.Payload != nil && hasCodexTokenCounts(rec.Payload.codexTokenCounts) {
		return rec.Payload.codexTokenCounts, rec.Payload.ID, true
	}
	if hasCodexTokenCounts(rec.codexTokenCounts) {
		return rec.codexTokenCounts, rec.ID, true
	}
	return codexTokenCounts{}, "", false
}

// extractFromTokenInfo skips a repeated event, whose running total equals the previous one.
func extractFromTokenInfo(info *codexTokenInfo, id string, state *codexFileState) (codexTokenCounts, string, bool) {
	if info.LastTokenUsage != nil && hasCodexTokenCounts(*info.LastTokenUsage) {
		if info.TotalTokenUsage != nil {
			if state.hasPrev && *info.TotalTokenUsage == state.prevTotal {
				return codexTokenCounts{}, "", false
			}
			state.prevTotal = *info.TotalTokenUsage
			state.hasPrev = true
		}
		return *info.LastTokenUsage, id, true
	}
	if info.TotalTokenUsage == nil || !hasCodexTokenCounts(*info.TotalTokenUsage) {
		return codexTokenCounts{}, "", false
	}
	tot := *info.TotalTokenUsage
	if !state.hasPrev {
		state.prevTotal = tot
		state.hasPrev = true
		return tot, id, true
	}
	delta := diffCodexCounts(tot, state.prevTotal)
	state.prevTotal = tot
	return delta, id, hasCodexTokenCounts(delta)
}

func flattenCodexRawUsage(u *codexRawUsage) codexTokenCounts {
	c := u.codexTokenCounts
	if u.InputDetails != nil && c.CachedInputTokens == 0 {
		c.CachedInputTokens = u.InputDetails.CachedTokens
	}
	if u.OutputDetails != nil && c.ReasoningOutputTokens == 0 {
		c.ReasoningOutputTokens = u.OutputDetails.ReasoningTokens
	}
	return c
}

func hasCodexTokenCounts(c codexTokenCounts) bool {
	return c.InputTokens > 0 || c.OutputTokens > 0 || c.CachedInputTokens > 0 ||
		c.CacheReadInputTokens > 0 || c.CacheWriteInputTokens > 0 || c.TotalTokens > 0
}

func diffCodexCounts(cur, prev codexTokenCounts) codexTokenCounts {
	if cur.InputTokens < prev.InputTokens || cur.OutputTokens < prev.OutputTokens {
		return cur
	}
	return codexTokenCounts{
		InputTokens:           max(cur.InputTokens-prev.InputTokens, 0),
		CachedInputTokens:     max(cur.CachedInputTokens-prev.CachedInputTokens, 0),
		CacheReadInputTokens:  max(cur.CacheReadInputTokens-prev.CacheReadInputTokens, 0),
		CacheWriteInputTokens: max(cur.CacheWriteInputTokens-prev.CacheWriteInputTokens, 0),
		OutputTokens:          max(cur.OutputTokens-prev.OutputTokens, 0),
		ReasoningOutputTokens: max(cur.ReasoningOutputTokens-prev.ReasoningOutputTokens, 0),
		ReasoningTokens:       max(cur.ReasoningTokens-prev.ReasoningTokens, 0),
		TotalTokens:           max(cur.TotalTokens-prev.TotalTokens, 0),
	}
}

func normalizeCodexUsage(c codexTokenCounts) meter.Usage {
	cacheRead := max(c.CachedInputTokens, c.CacheReadInputTokens)
	cacheWrite := max(c.CacheWriteInputTokens, 0)
	in := c.InputTokens
	if in >= cacheRead+cacheWrite && (cacheRead > 0 || cacheWrite > 0) {
		in -= cacheRead + cacheWrite
	}
	reasoning := max(c.ReasoningOutputTokens, c.ReasoningTokens)
	out := c.OutputTokens
	if out == 0 && reasoning > 0 {
		out = reasoning
	}
	return meter.Usage{
		InputTokens:      max(in, 0),
		OutputTokens:     max(out, 0),
		CacheReadTokens:  max(cacheRead, 0),
		CacheWriteTokens: cacheWrite,
		ReasoningTokens:  max(reasoning, 0),
		Requests:         1,
	}
}
