package usageimport

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// PiNormalizer imports Pi session JSONL transcripts.
type PiNormalizer struct {
	RootDirs []string
}

// NewPiNormalizer constructs a PiNormalizer searching standard Pi session directories.
func NewPiNormalizer() *PiNormalizer {
	return &PiNormalizer{}
}

// Name returns the canonical normalizer identifier.
func (n *PiNormalizer) Name() string { return "pi" }

// Discover locates Pi session JSONL files under standard Pi directories.
func (n *PiNormalizer) Discover(ctx context.Context) ([]string, error) {
	roots := n.RootDirs
	if len(roots) == 0 {
		roots = defaultPiRoots()
	}
	return discoverFiles(ctx, roots, func(_ string, d fs.DirEntry) bool {
		return strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl")
	})
}

func defaultPiRoots() []string {
	var roots []string
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		roots = append(roots, dir)
	}
	if dir := os.Getenv("PI_HOME"); dir != "" {
		roots = append(roots, dir)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, filepath.Join(home, ".pi"))
	}
	return roots
}

// ParseFile incrementally parses a Pi session JSONL file from fromOffset.
func (n *PiNormalizer) ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	state := &piFileState{
		sessionID: strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
	}
	return parseJSONLFile(ctx, path, fromOffset, func(lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
		row, ok, malformed := n.parseLine(path, lineOffset, line, state)
		if malformed || !ok {
			return nil, false, malformed
		}
		return []meter.UsageRow{row}, true, false
	})
}

type piFileState struct {
	sessionID string
	model     string
	provider  string
}

type piLine struct {
	ID        string     `json:"id"`
	Type      string     `json:"type"`
	SessionID string     `json:"sessionId"`
	Agent     string     `json:"agent"`
	Model     string     `json:"model"`
	ModelID   string     `json:"modelId"`
	Provider  string     `json:"provider"`
	Timestamp any        `json:"timestamp"`
	Message   *piMessage `json:"message"`
	Usage     *piUsage   `json:"usage"`
}

type piMessage struct {
	ID        string   `json:"id"`
	Role      string   `json:"role"`
	Model     string   `json:"model"`
	Provider  string   `json:"provider"`
	Timestamp any      `json:"timestamp"`
	Usage     *piUsage `json:"usage"`
}

type piUsage struct {
	Input        int64   `json:"input"`
	Output       int64   `json:"output"`
	CacheRead    int64   `json:"cacheRead"`
	CacheWrite   int64   `json:"cacheWrite"`
	CacheWrite1h int64   `json:"cacheWrite1h"`
	Reasoning    int64   `json:"reasoning"`
	TotalTokens  int64   `json:"totalTokens"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CacheRToks   int64   `json:"cache_read_tokens"`
	CacheWToks   int64   `json:"cache_write_tokens"`
	Cost         *piCost `json:"cost"`
}

type piCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
}

func (n *PiNormalizer) parseLine(
	path string,
	lineOffset int64,
	line []byte,
	state *piFileState,
) (meter.UsageRow, bool, bool) {
	var rec piLine
	if err := json.Unmarshal(line, &rec); err != nil {
		return meter.UsageRow{}, false, true
	}
	updatePiState(&rec, state)
	rawUsage, model, provider, msgID, ts, ok := extractPiRecord(&rec, state)
	if !ok {
		return meter.UsageRow{}, false, false
	}
	u := normalizePiUsage(*rawUsage)
	if u.TotalTokens() <= 0 {
		return meter.UsageRow{}, false, false
	}
	return buildPiRow(n.Name(), path, lineOffset, &rec, state, u, rawUsage.Cost, model, provider, msgID, ts), true, false
}

func updatePiState(rec *piLine, state *piFileState) {
	if rec.Type == "session" && strings.TrimSpace(rec.ID) != "" {
		state.sessionID = strings.TrimSpace(rec.ID)
	}
	if s := strings.TrimSpace(rec.SessionID); s != "" {
		state.sessionID = s
	}
	if m := cleanModel(firstNonEmpty(rec.Model, rec.ModelID)); m != "" {
		state.model = m
	}
	if p := strings.TrimSpace(rec.Provider); p != "" {
		state.provider = p
	}
}

func extractPiRecord(rec *piLine, state *piFileState) (*piUsage, string, string, string, any, bool) {
	rawUsage := rec.Usage
	model := firstNonEmpty(rec.Model, rec.ModelID, state.model)
	provider := firstNonEmpty(rec.Provider, state.provider)
	msgID := rec.ID
	ts := rec.Timestamp
	if rec.Message != nil {
		if rec.Message.Role != "" && rec.Message.Role != "assistant" {
			return nil, "", "", "", nil, false
		}
		if rec.Message.Usage != nil {
			rawUsage = rec.Message.Usage
		}
		model = firstNonEmpty(rec.Message.Model, model)
		provider = firstNonEmpty(rec.Message.Provider, provider)
		msgID = firstNonEmpty(rec.Message.ID, msgID)
		if ts == nil {
			ts = rec.Message.Timestamp
		}
	}
	if rawUsage == nil || !hasPiUsage(*rawUsage) {
		return nil, "", "", "", nil, false
	}
	return rawUsage, model, provider, msgID, ts, true
}

func hasPiUsage(u piUsage) bool {
	return u.Input > 0 || u.Output > 0 || u.CacheRead > 0 || u.CacheWrite > 0 ||
		u.Reasoning > 0 || u.TotalTokens > 0 || u.InputTokens > 0 ||
		u.OutputTokens > 0 || u.CacheRToks > 0 || u.CacheWToks > 0
}

func normalizePiUsage(raw piUsage) meter.Usage {
	in := max(raw.Input, raw.InputTokens)
	out := max(raw.Output, raw.OutputTokens)
	cr := max(raw.CacheRead, raw.CacheRToks)
	cw := max(raw.CacheWrite, raw.CacheWToks)
	return meter.Usage{
		InputTokens:      max(in, 0),
		OutputTokens:     max(out, 0),
		CacheReadTokens:  max(cr, 0),
		CacheWriteTokens: max(cw, 0),
		ReasoningTokens:  max(raw.Reasoning, 0),
		Requests:         1,
	}
}

func buildPiRow(
	normName, path string,
	lineOffset int64,
	rec *piLine,
	state *piFileState,
	u meter.Usage,
	cost *piCost,
	model, provider, msgID string,
	ts any,
) meter.UsageRow {
	key := strings.TrimSpace(msgID)
	if key == "" {
		key = strconv.FormatInt(lineOffset, 10)
	}
	if provider == "" {
		provider = "pi"
	}
	var costUSD float64
	if cost != nil {
		costUSD = cost.Total
	}
	micros := usdToMicros(costUSD)
	billing := meter.BillingSubscription
	var spend meter.Spend
	if micros > 0 {
		billing = meter.BillingAPI
		spend = meter.Spend{USDMicros: micros, Billing: billing}
	}
	return meter.UsageRow{
		Schema:    SchemaVersion,
		ID:        rowID(normName, path, key),
		Timestamp: parseTimestamp(ts, time.Now().UTC()),
		Source:    meter.SourceTranscript,
		Agent:     firstNonEmpty(rec.Agent, "pi"),
		Provider:  provider,
		Profile:   provider,
		Model:     cleanModel(model),
		Billing:   billing,
		Usage:     u,
		Spend:     spend,
		SessionID: state.sessionID,
	}
}
