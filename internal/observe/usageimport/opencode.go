package usageimport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// OpencodeNormalizer imports OpenCode session and message JSON/JSONL files.
type OpencodeNormalizer struct {
	RootDirs []string
}

// NewOpencodeNormalizer constructs an OpencodeNormalizer searching standard OpenCode directories.
func NewOpencodeNormalizer() *OpencodeNormalizer {
	return &OpencodeNormalizer{}
}

// Name returns the canonical normalizer identifier.
func (n *OpencodeNormalizer) Name() string { return "opencode" }

// Discover locates OpenCode session and message JSON/JSONL files under config and data directories.
func (n *OpencodeNormalizer) Discover(ctx context.Context) ([]string, error) {
	roots := n.RootDirs
	if len(roots) == 0 {
		roots = defaultOpencodeRoots()
	}
	return discoverFiles(ctx, roots, isOpencodeTranscript)
}

func defaultOpencodeRoots() []string {
	roots := []string{paths.OpencodeConfigDir()}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		roots = append(roots, filepath.Join(xdg, "opencode"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, filepath.Join(home, ".local", "share", "opencode"))
	}
	return roots
}

func isOpencodeTranscript(_ string, d fs.DirEntry) bool {
	name := strings.ToLower(d.Name())
	switch name {
	case "opencode.json", "config.json", "auth.json", "package.json", "tsconfig.json":
		return false
	}
	return strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".jsonl")
}

// ParseFile parses an OpenCode JSON or JSONL file starting at fromOffset.
func (n *OpencodeNormalizer) ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	if strings.HasSuffix(strings.ToLower(path), ".json") {
		return n.parseJSONOrJSONL(ctx, path, fromOffset)
	}
	return n.parseOpencodeJSONL(ctx, path, fromOffset)
}

func (n *OpencodeNormalizer) parseOpencodeJSONL(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	defaultSession := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return parseJSONLFile(ctx, path, fromOffset, false, func(lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
		return n.parseRecordBytes(path, strconv.FormatInt(lineOffset, 10), defaultSession, line)
	})
}

func (n *OpencodeNormalizer) parseJSONOrJSONL(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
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
	return n.parseOpencodeJSONL(ctx, path, fromOffset)
}

type opencodeRecord struct {
	ID         string           `json:"id"`
	Role       string           `json:"role"`
	SessionID  string           `json:"sessionID"`
	SessionAlt string           `json:"session_id"`
	ProviderID string           `json:"providerID"`
	Provider   string           `json:"provider"`
	ModelID    string           `json:"modelID"`
	Model      string           `json:"model"`
	Cost       usd              `json:"cost"`
	Timestamp  any              `json:"timestamp"`
	Time       *opencodeTime    `json:"time"`
	Tokens     *opencodeTokens  `json:"tokens"`
	Part       *opencodePart    `json:"part"`
	Data       *opencodeRecord  `json:"data"`
	Messages   []opencodeRecord `json:"messages"`
}

type opencodeTime struct {
	Created   any `json:"created"`
	Completed any `json:"completed"`
}

type opencodePart struct {
	ID     string          `json:"id"`
	Cost   usd             `json:"cost"`
	Tokens *opencodeTokens `json:"tokens"`
}

type opencodeTokens struct {
	Input     int64          `json:"input"`
	Output    int64          `json:"output"`
	Reasoning int64          `json:"reasoning"`
	Total     int64          `json:"total"`
	Cache     *opencodeCache `json:"cache"`
}

type opencodeCache struct {
	Read  int64 `json:"read"`
	Write int64 `json:"write"`
}

func (n *OpencodeNormalizer) parseRecordBytes(
	path, defaultKey, defaultSession string,
	data []byte,
) ([]meter.UsageRow, bool, bool) {
	if len(data) > 0 && data[0] == '[' {
		var list []opencodeRecord
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, false, true
		}
		rows := n.collectOpencodeMessages(path, defaultSession, list)
		return rows, len(rows) > 0, false
	}
	var rec opencodeRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, false, true
	}
	if rec.Data != nil {
		merged := *rec.Data
		merged.ID = firstNonEmpty(merged.ID, rec.ID)
		merged.SessionID = firstNonEmpty(merged.SessionID, rec.SessionID, rec.SessionAlt)
		rec = merged
	}
	if len(rec.Messages) > 0 {
		sid := firstNonEmpty(rec.SessionID, rec.SessionAlt, defaultSession)
		rows := n.collectOpencodeMessages(path, sid, rec.Messages)
		return rows, len(rows) > 0, false
	}
	row, ok := n.singleOpencodeRow(path, defaultKey, defaultSession, &rec)
	if !ok {
		return nil, false, false
	}
	return []meter.UsageRow{row}, true, false
}

func (n *OpencodeNormalizer) collectOpencodeMessages(
	path, sessionID string,
	msgs []opencodeRecord,
) []meter.UsageRow {
	var out []meter.UsageRow
	for i := range msgs {
		key := "msg-" + strconv.Itoa(i)
		if row, ok := n.singleOpencodeRow(path, key, sessionID, &msgs[i]); ok {
			out = append(out, row)
		}
	}
	return out
}

func (n *OpencodeNormalizer) singleOpencodeRow(
	path, fallbackKey, defaultSession string,
	rec *opencodeRecord,
) (meter.UsageRow, bool) {
	if rec.Role != "" && rec.Role != "assistant" {
		return meter.UsageRow{}, false
	}
	toks := rec.Tokens
	cost := rec.Cost
	key := rec.ID
	if toks == nil && rec.Part != nil {
		toks = rec.Part.Tokens
		if cost == 0 {
			cost = rec.Part.Cost
		}
		key = firstNonEmpty(rec.Part.ID, key)
	}
	if toks == nil || !hasOpencodeTokens(*toks) {
		return meter.UsageRow{}, false
	}
	u := normalizeOpencodeTokens(*toks)
	if u.TotalTokens() <= 0 {
		return meter.UsageRow{}, false
	}
	return buildOpencodeRow(n.Name(), path, firstNonEmpty(key, fallbackKey), defaultSession, rec, u, cost), true
}

func hasOpencodeTokens(t opencodeTokens) bool {
	if t.Input > 0 || t.Output > 0 || t.Reasoning > 0 || t.Total > 0 {
		return true
	}
	return t.Cache != nil && (t.Cache.Read > 0 || t.Cache.Write > 0)
}

func normalizeOpencodeTokens(t opencodeTokens) meter.Usage {
	var cr, cw int64
	if t.Cache != nil {
		cr = max(t.Cache.Read, 0)
		cw = max(t.Cache.Write, 0)
	}
	reas := max(t.Reasoning, 0)
	out := max(t.Output, 0) + reas
	return meter.Usage{
		InputTokens:      max(t.Input, 0),
		OutputTokens:     out,
		CacheReadTokens:  cr,
		CacheWriteTokens: cw,
		ReasoningTokens:  reas,
		Requests:         1,
	}
}

func buildOpencodeRow(
	normName, path, key, defaultSession string,
	rec *opencodeRecord,
	u meter.Usage,
	cost usd,
) meter.UsageRow {
	provider := firstNonEmpty(rec.ProviderID, rec.Provider, "opencode")
	model := cleanModel(firstNonEmpty(rec.ModelID, rec.Model))
	sessionID := firstNonEmpty(rec.SessionID, rec.SessionAlt, defaultSession)
	micros := meter.MicroUSD(cost)
	billing := meter.BillingSubscription
	var spend meter.Spend
	if micros > 0 {
		billing = meter.BillingAPI
		spend = meter.Spend{USDMicros: micros, Billing: billing}
	}
	return meter.UsageRow{
		Schema:    SchemaVersion,
		ID:        rowID(normName, path, key),
		Timestamp: resolveOpencodeTime(rec),
		Source:    meter.SourceTranscript,
		Agent:     "opencode",
		Provider:  provider,
		Profile:   provider,
		Model:     model,
		Billing:   billing,
		Usage:     u,
		Spend:     spend,
		SessionID: sessionID,
	}
}

func resolveOpencodeTime(rec *opencodeRecord) time.Time {
	if rec.Time != nil {
		if rec.Time.Completed != nil {
			return parseTimestamp(rec.Time.Completed, time.Now().UTC())
		}
		if rec.Time.Created != nil {
			return parseTimestamp(rec.Time.Created, time.Now().UTC())
		}
	}
	return parseTimestamp(rec.Timestamp, time.Now().UTC())
}
