package usageimport

import (
	"context"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// WireNormalizer imports proxy ledger and wire token usage JSONL files.
type WireNormalizer struct {
	RootDir string
}

// NewWireNormalizer constructs a WireNormalizer rooted at the default state usage directory.
func NewWireNormalizer() *WireNormalizer {
	return &WireNormalizer{}
}

// Name returns the canonical normalizer identifier.
func (n *WireNormalizer) Name() string { return "wire" }

// Discover locates JSONL usage logs under the state usage directory.
func (n *WireNormalizer) Discover(ctx context.Context) ([]string, error) {
	root := n.RootDir
	if root == "" {
		root = filepath.Join(paths.StateDir(), "usage")
	}
	return discoverFiles(ctx, []string{root}, func(rel string, d fs.DirEntry) bool {
		if strings.HasPrefix(rel, "holds/") || rel == "holds" {
			return false
		}
		return strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl")
	})
}

// ParseFile incrementally parses wire or ledger JSONL lines starting at fromOffset.
func (n *WireNormalizer) ParseFile(ctx context.Context, path string, fromOffset int64) (ParseResult, error) {
	return parseJSONLFile(ctx, path, fromOffset, false, func(lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
		return n.parseLine(path, lineOffset, line)
	})
}

type wireEnvelope struct {
	Schema     int                `json:"schema"`
	ID         string             `json:"id"`
	Type       string             `json:"type"`
	At         any                `json:"at"`
	Ts         any                `json:"ts"`
	Timestamp  any                `json:"timestamp"`
	Source     meter.Source       `json:"source"`
	Agent      string             `json:"agent"`
	Provider   string             `json:"provider"`
	Profile    string             `json:"profile"`
	Model      string             `json:"model"`
	Billing    meter.Billing      `json:"billing"`
	Run        ids.RunID          `json:"run"`
	Dispatch   ids.DispatchID     `json:"dispatch"`
	Session    string             `json:"session"`
	SessionID  string             `json:"session_id"`
	TotalMS    int64              `json:"total_ms"`
	DurationMS int64              `json:"duration_ms"`
	CostUSD    usd                `json:"cost_usd"`
	Input      int64              `json:"input"`
	Output     int64              `json:"output"`
	CacheRead  int64              `json:"cache_read"`
	CacheWrite int64              `json:"cache_write"`
	Reasoning  int64              `json:"reasoning"`
	InputToks  int64              `json:"input_tokens"`
	OutputToks int64              `json:"output_tokens"`
	PromptToks int64              `json:"prompt_tokens"`
	CompToks   int64              `json:"completion_tokens"`
	CacheRToks int64              `json:"cache_read_tokens"`
	CacheWToks int64              `json:"cache_creation_tokens"`
	ReasonToks int64              `json:"reasoning_tokens"`
	Calls      int64              `json:"calls"`
	Usage      *wireNestedUsage   `json:"usage"`
	Spend      *meter.Spend       `json:"spend"`
	Tries      []meter.TrySummary `json:"tries"`
	Losses     []loss.Loss        `json:"losses"`
}

type wireNestedUsage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	Calls            int64 `json:"calls"`
	CostUSD          usd   `json:"cost_usd"`
}

func (n *WireNormalizer) parseLine(path string, lineOffset int64, line []byte) ([]meter.UsageRow, bool, bool) {
	var env wireEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return nil, false, true
	}
	if env.canonical() {
		return canonicalRow(line)
	}
	usage, costUSD, ok := extractWireUsage(&env)
	if !ok {
		return nil, false, false
	}
	row := buildWireRow(n.Name(), path, lineOffset, &env, usage, costUSD)
	return []meter.UsageRow{row}, true, false
}

// canonical reports a line that already is a ledger meter.UsageRow: versioned, with a "<source>:<key>" id.
func (env *wireEnvelope) canonical() bool {
	return env.Schema > 0 && env.Source.Valid() && strings.Contains(env.ID, ":")
}

// canonicalRow keeps a ledger row's id and schema, so the ledger's own indexing and this import meet on one key.
func canonicalRow(line []byte) ([]meter.UsageRow, bool, bool) {
	var row meter.UsageRow
	if err := json.Unmarshal(line, &row); err != nil {
		return nil, false, true
	}
	if row.Billing.Valid() {
		row.Spend.Billing = row.Billing
	}
	row.Spend = unchargedSpend(row.Spend)
	return []meter.UsageRow{row}, true, false
}

// unchargedSpend moves a charged amount on a subscription or free row to the shadow side: only api rows cost money.
func unchargedSpend(sp meter.Spend) meter.Spend {
	if sp.Billing != meter.BillingSubscription && sp.Billing != meter.BillingFree {
		return sp
	}
	if sp.ShadowMicros == 0 {
		sp.ShadowMicros = sp.USDMicros
	}
	sp.USDMicros = 0
	return sp
}

func extractWireUsage(env *wireEnvelope) (meter.Usage, usd, bool) {
	if env.Usage != nil {
		in := env.Usage.InputTokens
		if in == 0 && env.Usage.PromptTokens > 0 {
			in = env.Usage.PromptTokens
		}
		out := env.Usage.OutputTokens
		if out == 0 && env.Usage.CompletionTokens > 0 {
			out = env.Usage.CompletionTokens
		}
		calls := env.Usage.Calls
		if calls <= 0 {
			calls = 1
		}
		u := meter.Usage{
			InputTokens:      in,
			OutputTokens:     out,
			CacheReadTokens:  env.Usage.CacheReadTokens,
			CacheWriteTokens: env.Usage.CacheWriteTokens,
			ReasoningTokens:  env.Usage.ReasoningTokens,
			Requests:         calls,
		}
		cost := env.CostUSD
		if cost == 0 {
			cost = env.Usage.CostUSD
		}
		return u, cost, !u.IsZero() || env.Schema > 0 || env.Type == "usage"
	}
	return extractFlatWireUsage(env)
}

func extractFlatWireUsage(env *wireEnvelope) (meter.Usage, usd, bool) {
	in := max(env.Input, max(env.InputToks, env.PromptToks))
	out := max(env.Output, max(env.OutputToks, env.CompToks))
	cr := max(env.CacheRead, env.CacheRToks)
	cw := max(env.CacheWrite, env.CacheWToks)
	reas := max(env.Reasoning, env.ReasonToks)
	u := meter.Usage{
		InputTokens:      in,
		OutputTokens:     out,
		CacheReadTokens:  cr,
		CacheWriteTokens: cw,
		ReasoningTokens:  reas,
	}
	hasTokens := !u.IsZero()
	if !hasTokens && env.Schema == 0 && env.CostUSD <= 0 {
		return meter.Usage{}, 0, false
	}
	calls := env.Calls
	if calls <= 0 {
		calls = 1
	}
	u.Requests = calls
	return u, env.CostUSD, true
}

func buildWireRow(
	normName, path string,
	lineOffset int64,
	env *wireEnvelope,
	usage meter.Usage,
	costUSD usd,
) meter.UsageRow {
	key := firstNonEmpty(env.ID, strconv.FormatInt(lineOffset, 10))
	src := env.Source
	if !src.Valid() {
		src = meter.SourceWire
	}
	provider := firstNonEmpty(env.Provider, "wire")
	profile := firstNonEmpty(env.Profile, provider)
	billing, spend := resolveWireSpend(env, costUSD)
	dur := env.TotalMS
	if dur == 0 {
		dur = env.DurationMS
	}
	return meter.UsageRow{
		Schema:     SchemaVersion,
		ID:         rowID(normName, path, key),
		Timestamp:  resolveWireTime(env),
		Source:     src,
		Agent:      strings.TrimSpace(env.Agent),
		Provider:   provider,
		Profile:    profile,
		Model:      cleanModel(env.Model),
		Billing:    billing,
		Usage:      usage,
		Spend:      spend,
		Run:        env.Run,
		Dispatch:   env.Dispatch,
		SessionID:  firstNonEmpty(env.Session, env.SessionID),
		DurationMS: dur,
		Tries:      env.Tries,
		Losses:     env.Losses,
	}
}

func resolveWireTime(env *wireEnvelope) time.Time {
	if env.At != nil {
		return parseTimestamp(env.At, time.Now().UTC())
	}
	if env.Ts != nil {
		return parseTimestamp(env.Ts, time.Now().UTC())
	}
	return parseTimestamp(env.Timestamp, time.Now().UTC())
}

// resolveWireSpend settles billing first, then the amount: a subscription or free line never keeps a charge.
func resolveWireSpend(env *wireEnvelope, cost usd) (meter.Billing, meter.Spend) {
	billing := env.Billing
	var sp meter.Spend
	if env.Spend != nil {
		sp = *env.Spend
		if !billing.Valid() {
			billing = sp.Billing
		}
		if !billing.Valid() {
			billing = meter.BillingAPI
		}
	} else {
		if !billing.Valid() {
			billing = meter.BillingUnknown
			if cost > 0 {
				billing = meter.BillingAPI
			}
		}
		sp.USDMicros = meter.MicroUSD(cost)
	}
	sp.Billing = billing
	return billing, unchargedSpend(sp)
}
