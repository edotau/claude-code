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

// CopilotNormalizer imports GitHub Copilot CLI session and usage JSONL files.
type CopilotNormalizer struct {
	RootDir string
}

// NewCopilotNormalizer constructs a CopilotNormalizer rooted at paths.CopilotHome().
func NewCopilotNormalizer() *CopilotNormalizer {
	return &CopilotNormalizer{}
}

// Name returns the canonical normalizer identifier.
func (n *CopilotNormalizer) Name() string { return "copilot" }

// Discover locates Copilot session and usage JSONL files under paths.CopilotHome().
func (n *CopilotNormalizer) Discover(ctx context.Context) ([]string, error) {
	root := n.RootDir
	if root == "" {
		root = paths.CopilotHome()
	}
	return discoverFiles(ctx, []string{root}, func(_ string, d fs.DirEntry) bool {
		return strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl")
	})
}

// ParseFile reports rows at or after fromOffset; earlier lines are replayed so the session's model carries over.
func (n *CopilotNormalizer) ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	defaultSession := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	var currentModel string
	return parseJSONLFile(ctx, path, fromOffset, true, func(lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
		row, ok, malformed := n.parseLine(path, lineOffset, line, defaultSession, &currentModel)
		if malformed || !ok {
			return nil, false, malformed
		}
		return []meter.UsageRow{row}, true, false
	})
}

type copilotLine struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	SessionID    string          `json:"session_id"`
	SessionIDAlt string          `json:"sessionId"`
	Model        string          `json:"model"`
	Timestamp    any             `json:"timestamp"`
	CreatedAt    any             `json:"created_at"`
	At           any             `json:"at"`
	Data         *copilotPayload `json:"data"`
	Usage        *copilotPayload `json:"usage"`
	Message      *copilotMessage `json:"message"`
	copilotTokens
}

type copilotMessage struct {
	ID    string          `json:"id"`
	Model string          `json:"model"`
	Usage *copilotPayload `json:"usage"`
}

type copilotPayload struct {
	ID           string         `json:"id"`
	Model        string         `json:"model"`
	SessionID    string         `json:"session_id"`
	SessionIDAlt string         `json:"sessionId"`
	Usage        *copilotTokens `json:"usage"`
	copilotTokens
}

type copilotTokens struct {
	InputTokens      int64 `json:"input_tokens"`
	InputTokensAlt   int64 `json:"inputTokens"`
	PromptTokens     int64 `json:"prompt_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	OutputTokensAlt  int64 `json:"outputTokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheReadAlt     int64 `json:"cacheReadTokens"`
	CachedTokens     int64 `json:"cached_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	CacheWriteAlt    int64 `json:"cacheWriteTokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
	ReasoningAlt     int64 `json:"reasoningTokens"`
	CostUSD          usd   `json:"cost_usd"`
	Cost             usd   `json:"cost"`
}

func (n *CopilotNormalizer) parseLine(
	path string,
	lineOffset int64,
	line []byte,
	defaultSession string,
	currentModel *string,
) (meter.UsageRow, bool, bool) {
	var rec copilotLine
	if err := json.Unmarshal(line, &rec); err != nil {
		return meter.UsageRow{}, false, true
	}
	toks, model, sessionID, msgID, ok := extractCopilotRecord(&rec, *currentModel)
	if model != "" {
		*currentModel = model
	}
	if !ok || isProxiedWorkspaceModel(model) {
		return meter.UsageRow{}, false, false
	}
	u := normalizeCopilotTokens(toks)
	if u.TotalTokens() <= 0 {
		return meter.UsageRow{}, false, false
	}
	key := firstNonEmpty(msgID, strconv.FormatInt(lineOffset, 10))
	sid := firstNonEmpty(sessionID, defaultSession)
	micros := meter.MicroUSD(max(toks.CostUSD, toks.Cost))
	billing := meter.BillingSubscription
	var spend meter.Spend
	if micros > 0 {
		spend = meter.Spend{ShadowMicros: micros, Billing: billing}
	}
	return meter.UsageRow{
		Schema:    SchemaVersion,
		ID:        rowID(n.Name(), path, key),
		Timestamp: resolveCopilotTime(&rec),
		Source:    meter.SourceTranscript,
		Agent:     "copilot",
		Provider:  "github",
		Profile:   "copilot",
		Model:     cleanModel(model),
		Billing:   billing,
		Usage:     u,
		Spend:     spend,
		SessionID: sid,
	}, true, false
}

func extractCopilotRecord(rec *copilotLine, fallbackModel string) (copilotTokens, string, string, string, bool) {
	model := firstNonEmpty(rec.Model, fallbackModel)
	sessionID := firstNonEmpty(rec.SessionID, rec.SessionIDAlt)
	msgID := rec.ID
	if rec.Data != nil {
		model = firstNonEmpty(rec.Data.Model, model)
		sessionID = firstNonEmpty(rec.Data.SessionID, rec.Data.SessionIDAlt, sessionID)
		msgID = firstNonEmpty(rec.Data.ID, msgID)
		if rec.Data.Usage != nil && hasCopilotTokens(*rec.Data.Usage) {
			return *rec.Data.Usage, model, sessionID, msgID, true
		}
		if hasCopilotTokens(rec.Data.copilotTokens) {
			return rec.Data.copilotTokens, model, sessionID, msgID, true
		}
	}
	if rec.Message != nil {
		model = firstNonEmpty(rec.Message.Model, model)
		msgID = firstNonEmpty(rec.Message.ID, msgID)
		if rec.Message.Usage != nil && hasCopilotTokens(rec.Message.Usage.copilotTokens) {
			return rec.Message.Usage.copilotTokens, model, sessionID, msgID, true
		}
	}
	if rec.Usage != nil && hasCopilotTokens(rec.Usage.copilotTokens) {
		return rec.Usage.copilotTokens, model, sessionID, msgID, true
	}
	if hasCopilotTokens(rec.copilotTokens) {
		return rec.copilotTokens, model, sessionID, msgID, true
	}
	return copilotTokens{}, model, sessionID, msgID, false
}

func hasCopilotTokens(t copilotTokens) bool {
	return t.InputTokens > 0 || t.InputTokensAlt > 0 || t.PromptTokens > 0 ||
		t.OutputTokens > 0 || t.OutputTokensAlt > 0 || t.CompletionTokens > 0 ||
		t.CacheReadTokens > 0 || t.CacheReadAlt > 0 || t.CachedTokens > 0 ||
		t.CacheWriteTokens > 0 || t.CacheWriteAlt > 0
}

func normalizeCopilotTokens(t copilotTokens) meter.Usage {
	in := max(t.InputTokens, max(t.InputTokensAlt, t.PromptTokens))
	out := max(t.OutputTokens, max(t.OutputTokensAlt, t.CompletionTokens))
	cr := max(t.CacheReadTokens, max(t.CacheReadAlt, t.CachedTokens))
	cw := max(t.CacheWriteTokens, t.CacheWriteAlt)
	reas := max(t.ReasoningTokens, t.ReasoningAlt)
	return meter.Usage{
		InputTokens:      max(in, 0),
		OutputTokens:     max(out, 0),
		CacheReadTokens:  max(cr, 0),
		CacheWriteTokens: max(cw, 0),
		ReasoningTokens:  max(reas, 0),
		Requests:         1,
	}
}

func resolveCopilotTime(rec *copilotLine) time.Time {
	if rec.Timestamp != nil {
		return parseTimestamp(rec.Timestamp, time.Now().UTC())
	}
	if rec.CreatedAt != nil {
		return parseTimestamp(rec.CreatedAt, time.Now().UTC())
	}
	return parseTimestamp(rec.At, time.Now().UTC())
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
