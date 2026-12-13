package usageimport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// GeminiNormalizer imports Gemini CLI session JSON and JSONL transcripts.
type GeminiNormalizer struct {
	RootDir string
}

// NewGeminiNormalizer constructs a GeminiNormalizer rooted at paths.GeminiDir().
func NewGeminiNormalizer() *GeminiNormalizer {
	return &GeminiNormalizer{}
}

// Name returns the canonical normalizer identifier.
func (n *GeminiNormalizer) Name() string { return "gemini" }

// Discover locates Gemini CLI session files and Antigravity brain transcript.jsonl files under paths.GeminiDir().
func (n *GeminiNormalizer) Discover(ctx context.Context) ([]string, error) {
	root := n.RootDir
	if root == "" {
		root = paths.GeminiDir()
	}
	files, err := discoverFiles(ctx, []string{root}, isGeminiTranscript)
	if err != nil {
		return nil, err
	}
	brainGlob := filepath.Join(root, "antigravity", "brain", "*", ".system_generated", "logs", "transcript.jsonl")
	if matches, gerr := filepath.Glob(brainGlob); gerr == nil && len(matches) > 0 {
		files = append(files, matches...)
		slices.Sort(files)
		files = slices.Compact(files)
	}
	return files, nil
}

func isGeminiTranscript(_ string, d fs.DirEntry) bool {
	name := strings.ToLower(d.Name())
	switch name {
	case "settings.json", "oauth_creds.json", "google_accounts.json",
		"state.json", "projects.json", "trustedfolders.json", "package.json":
		return false
	}
	return strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".json")
}

// ParseFile parses a Gemini CLI JSONL or JSON session file.
func (n *GeminiNormalizer) ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	if strings.HasSuffix(strings.ToLower(path), ".json") {
		return n.parseJSONOrJSONL(ctx, path, fromOffset)
	}
	return n.parseGeminiJSONL(ctx, path, fromOffset)
}

func (n *GeminiNormalizer) parseGeminiJSONL(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	defaultSession := brainSessionID(path, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	return parseJSONLFile(ctx, path, fromOffset, false, func(lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
		return n.parseRecordBytes(path, strconv.FormatInt(lineOffset, 10), defaultSession, line)
	})
}

func brainSessionID(path, fallback string) string {
	const marker = "/antigravity/brain/"
	slashed := filepath.ToSlash(path)
	if _, rest, ok := strings.Cut(slashed, marker); ok {
		if cid, _, found := strings.Cut(rest, "/"); found && cid != "" {
			return cid
		}
	}
	return fallback
}

func (n *GeminiNormalizer) parseJSONOrJSONL(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	if err := ctx.Err(); err != nil {
		return ParseResult{}, err
	}
	file, info, err := openAndStat(path)
	if err != nil {
		return ParseResult{}, err
	}
	defer func() { _ = file.Close() }()

	// No offset shortcut: a document is rewritten in place, so the same size can hold new counts.
	size := info.Size()
	mtimeNS := info.ModTime().UnixNano()
	data, err := io.ReadAll(io.LimitReader(file, maxLineBytes))
	if err != nil {
		return ParseResult{}, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return ParseResult{NextOffset: size, MtimeNS: mtimeNS}, nil
	}
	defaultSession := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	rows, _, malformed := n.parseRecordBytes(path, "0", defaultSession, trimmed)
	if !malformed {
		// One valid document is done even with no usage yet; only text that is not one document is read as JSONL.
		return ParseResult{Rows: rows, NextOffset: size, MtimeNS: mtimeNS}, nil
	}
	return n.parseGeminiJSONL(ctx, path, fromOffset)
}

type geminiRecord struct {
	ID                 string          `json:"id"`
	StepIndex          *int            `json:"step_index"`
	SessionID          string          `json:"sessionId"`
	SessionIDAlt       string          `json:"session_id"`
	Model              string          `json:"model"`
	ModelVersion       string          `json:"modelVersion"`
	Timestamp          any             `json:"timestamp"`
	CreatedAt          any             `json:"created_at"`
	TopInputTokens     int64           `json:"input_tokens"`
	TopOutputTokens    int64           `json:"output_tokens"`
	TopThinkingTokens  int64           `json:"thinking_tokens"`
	TopCacheReadTokens int64           `json:"cache_read_tokens"`
	UsageMetadata      *geminiMetadata `json:"usageMetadata"`
	UsageMetaSnake     *geminiMetadata `json:"usage_metadata"`
	Tokens             *geminiTokens   `json:"tokens"`
	Usage              *geminiAgyUsage `json:"usage"`
	Response           *geminiResponse `json:"response"`
	Messages           []geminiRecord  `json:"messages"`
	geminiMetadata
}

type geminiResponse struct {
	ModelVersion  string          `json:"modelVersion"`
	UsageMetadata *geminiMetadata `json:"usageMetadata"`
}

type geminiMetadata struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	ToolUsePromptTokenCount int64 `json:"toolUsePromptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	TotalTokenCount         int64 `json:"totalTokenCount"`
}

type geminiTokens struct {
	Input    int64 `json:"input"`
	Output   int64 `json:"output"`
	Cached   int64 `json:"cached"`
	Thoughts int64 `json:"thoughts"`
	Tool     int64 `json:"tool"`
	Total    int64 `json:"total"`
}

type geminiAgyUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	CostUSD         usd   `json:"cost_usd"`
}

func (n *GeminiNormalizer) parseRecordBytes(
	path, defaultKey, defaultSession string,
	data []byte,
) ([]meter.UsageRow, bool, bool) {
	if len(data) > 0 && data[0] == '[' {
		var list []geminiRecord
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, false, true
		}
		rows := n.collectGeminiMessages(path, defaultSession, "", list)
		return rows, len(rows) > 0, false
	}
	var rec geminiRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, false, true
	}
	sessionID := firstNonEmpty(rec.SessionID, rec.SessionIDAlt, defaultSession)
	model := firstNonEmpty(rec.Model, rec.ModelVersion)
	if len(rec.Messages) > 0 {
		rows := n.collectGeminiMessages(path, sessionID, model, rec.Messages)
		return rows, len(rows) > 0, false
	}
	row, ok := n.singleGeminiRow(path, defaultKey, sessionID, model, &rec)
	if !ok {
		return nil, false, false
	}
	return []meter.UsageRow{row}, true, false
}

func (n *GeminiNormalizer) collectGeminiMessages(
	path, sessionID, fallbackModel string,
	msgs []geminiRecord,
) []meter.UsageRow {
	var out []meter.UsageRow
	for i := range msgs {
		fallbackKey := "msg-" + strconv.Itoa(i)
		row, ok := n.singleGeminiRow(path, fallbackKey, sessionID, fallbackModel, &msgs[i])
		if ok {
			out = append(out, row)
		}
	}
	return out
}

func (n *GeminiNormalizer) singleGeminiRow(
	path, fallbackKey, sessionID, fallbackModel string,
	rec *geminiRecord,
) (meter.UsageRow, bool) {
	u, cost, ok := extractGeminiUsage(rec)
	if !ok || u.TotalTokens() <= 0 {
		return meter.UsageRow{}, false
	}
	model := firstNonEmpty(rec.Model, rec.ModelVersion)
	if model == "" && rec.Response != nil {
		model = rec.Response.ModelVersion
	}
	model = firstNonEmpty(model, fallbackModel)
	if isProxiedWorkspaceModel(model) {
		return meter.UsageRow{}, false
	}
	key, sid, profile, rawTS := geminiRowMeta(path, fallbackKey, sessionID, rec)
	micros := meter.MicroUSD(cost)
	billing := meter.BillingSubscription
	var spend meter.Spend
	if micros > 0 {
		spend = meter.Spend{ShadowMicros: micros, Billing: billing}
	}
	return meter.UsageRow{
		Schema:    SchemaVersion,
		ID:        rowID(n.Name(), path, key),
		Timestamp: parseTimestamp(rawTS, time.Now().UTC()),
		Source:    meter.SourceTranscript,
		Agent:     "gemini",
		Provider:  "google",
		Profile:   profile,
		Model:     cleanModel(model),
		Billing:   billing,
		Usage:     u,
		Spend:     spend,
		SessionID: sid,
	}, true
}

func geminiRowMeta(path, fallbackKey, sessionID string, rec *geminiRecord) (key, sid, profile string, rawTS any) {
	key = rec.ID
	if key == "" && rec.StepIndex != nil {
		key = "step-" + strconv.Itoa(*rec.StepIndex)
	}
	key = firstNonEmpty(key, fallbackKey)
	sid = firstNonEmpty(rec.SessionID, rec.SessionIDAlt, sessionID)
	rawTS = rec.Timestamp
	if rawTS == nil {
		rawTS = rec.CreatedAt
	}
	profile = "gemini"
	if strings.Contains(filepath.ToSlash(path), "/antigravity/brain/") {
		profile = "agy"
	}
	return key, sid, profile, rawTS
}

func extractGeminiUsage(rec *geminiRecord) (meter.Usage, usd, bool) {
	meta := rec.UsageMetadata
	if meta == nil {
		meta = rec.UsageMetaSnake
	}
	if meta == nil && rec.Response != nil {
		meta = rec.Response.UsageMetadata
	}
	if meta == nil && hasGeminiMeta(rec.geminiMetadata) {
		meta = &rec.geminiMetadata
	}
	if meta != nil && hasGeminiMeta(*meta) {
		return usageFromGeminiMeta(*meta), 0, true
	}
	if rec.Tokens != nil && hasGeminiTokens(*rec.Tokens) {
		return usageFromGeminiTokens(*rec.Tokens), 0, true
	}
	if rec.Usage != nil && hasGeminiAgy(*rec.Usage) {
		return usageFromGeminiAgy(*rec.Usage), rec.Usage.CostUSD, true
	}
	top := geminiAgyUsage{
		InputTokens: rec.TopInputTokens, OutputTokens: rec.TopOutputTokens,
		ThinkingTokens: rec.TopThinkingTokens, CacheReadTokens: rec.TopCacheReadTokens,
	}
	if hasGeminiAgy(top) {
		return usageFromGeminiAgy(top), 0, true
	}
	return meter.Usage{}, 0, false
}

func usageFromGeminiAgy(a geminiAgyUsage) meter.Usage {
	return meter.Usage{
		InputTokens:     max(a.InputTokens, 0),
		OutputTokens:    max(a.OutputTokens+a.ThinkingTokens, 0),
		CacheReadTokens: max(a.CacheReadTokens, 0),
		ReasoningTokens: max(a.ThinkingTokens, 0),
		Requests:        1,
	}
}

func hasGeminiMeta(m geminiMetadata) bool {
	return m.PromptTokenCount > 0 || m.ToolUsePromptTokenCount > 0 ||
		m.CandidatesTokenCount > 0 || m.CachedContentTokenCount > 0 ||
		m.ThoughtsTokenCount > 0 || m.TotalTokenCount > 0
}

func usageFromGeminiMeta(m geminiMetadata) meter.Usage {
	prompt := m.PromptTokenCount + m.ToolUsePromptTokenCount
	cached := max(m.CachedContentTokenCount, 0)
	in := prompt
	if in >= cached && cached > 0 {
		in -= cached
	}
	thoughts := max(m.ThoughtsTokenCount, 0)
	out := max(m.CandidatesTokenCount, 0) + thoughts
	return meter.Usage{
		InputTokens:     max(in, 0),
		OutputTokens:    out,
		CacheReadTokens: cached,
		ReasoningTokens: thoughts,
		Requests:        1,
	}
}

func hasGeminiTokens(t geminiTokens) bool {
	return t.Input > 0 || t.Output > 0 || t.Cached > 0 || t.Thoughts > 0 || t.Tool > 0 || t.Total > 0
}

func usageFromGeminiTokens(t geminiTokens) meter.Usage {
	prompt := t.Input + t.Tool
	cached := max(t.Cached, 0)
	in := prompt
	if in >= cached && cached > 0 {
		in -= cached
	}
	thoughts := max(t.Thoughts, 0)
	out := max(t.Output, 0) + thoughts
	return meter.Usage{
		InputTokens:     max(in, 0),
		OutputTokens:    out,
		CacheReadTokens: cached,
		ReasoningTokens: thoughts,
		Requests:        1,
	}
}

func hasGeminiAgy(u geminiAgyUsage) bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 || u.ThinkingTokens > 0 || u.CacheReadTokens > 0
}
