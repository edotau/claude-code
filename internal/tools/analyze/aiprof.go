package analyze

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// AIProfileSummary captures KV prefix-cache efficiency, cache-bust attribution, reasoning bloat, and DAG span shares.
type AIProfileSummary struct {
	CacheHitRatePct       float64  `json:"cache_hit_rate_pct"`
	BaseCacheHitRatePct   float64  `json:"base_cache_hit_rate_pct,omitempty"`
	CacheDeltaPct         float64  `json:"cache_delta_pct,omitempty"`
	CacheBustDetected     bool     `json:"cache_bust_detected,omitempty"`
	CacheBustHint         string   `json:"cache_bust_hint,omitempty"`
	ReasoningTokensOp     float64  `json:"reasoning_tokens_op,omitempty"`
	ReasoningRatioPct     float64  `json:"reasoning_ratio_pct,omitempty"`
	ReasoningBloatAlert   bool     `json:"reasoning_bloat_alert,omitempty"`
	PrefillSharePct       float64  `json:"prefill_share_pct,omitempty"`
	DecodeSharePct        float64  `json:"decode_share_pct,omitempty"`
	ToolWaitSharePct      float64  `json:"tool_wait_share_pct,omitempty"`
	OrchestratorSharePct  float64  `json:"orchestrator_share_pct,omitempty"`
	WorkflowParallelism   float64  `json:"workflow_parallelism,omitempty"`
	CriticalStages        []string `json:"critical_stages,omitempty"`
	SpeculativeROIMsPer1K float64  `json:"speculative_roi_ms_per_1k_tokens,omitempty"`
	Insights              []string `json:"insights,omitempty"`
}

type aiEnvelopeExtras struct {
	ReasoningTokens  float64
	CacheWriteTokens float64
	TTFTMs           float64
	DecodeMs         float64
	ToolWaitMs       float64
	Parallelism      float64
	PromptPrefix     string
	StageDurations   map[string]float64
}

type aiRawEnvelope struct {
	ReasoningTokens float64 `json:"reasoning_tokens"`
	ThinkingTokens  float64 `json:"thinking_tokens"`
	TTFTMs          float64 `json:"ttft_ms"`
	PrefillMs       float64 `json:"prefill_ms"`
	DecodeMs        float64 `json:"decode_ms"`
	ToolWaitMs      float64 `json:"tool_wait_ms"`
	PromptPrefix    string  `json:"prompt_prefix"`
	Metrics         *struct {
		Parallelism float64 `json:"parallelism"`
	} `json:"metrics"`
	Usage struct {
		CacheCreationTokens      int64 `json:"cache_creation_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		ReasoningTokens          int64 `json:"reasoning_tokens"`
		ThinkingTokens           int64 `json:"thinking_tokens"`
		OutputTokensDetails      struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
	Stages []struct {
		Key        string  `json:"key"`
		DurationMS float64 `json:"duration_ms"`
		NotRun     bool    `json:"not_run"`
	} `json:"stages"`
}

func parseAIEnvelopeExtras(raw string) aiEnvelopeExtras {
	var env aiRawEnvelope
	if json.Unmarshal([]byte(raw), &env) != nil {
		return aiEnvelopeExtras{}
	}
	ex := aiEnvelopeExtras{
		ReasoningTokens: cmp.Or(
			env.ReasoningTokens, env.ThinkingTokens,
			float64(env.Usage.ReasoningTokens), float64(env.Usage.ThinkingTokens),
			float64(env.Usage.OutputTokensDetails.ReasoningTokens),
		),
		CacheWriteTokens: float64(cmp.Or(env.Usage.CacheCreationTokens, env.Usage.CacheCreationInputTokens)),
		TTFTMs:           cmp.Or(env.TTFTMs, env.PrefillMs),
		DecodeMs:         env.DecodeMs, ToolWaitMs: env.ToolWaitMs, PromptPrefix: env.PromptPrefix,
	}
	if env.Metrics != nil && env.Metrics.Parallelism > 0 {
		ex.Parallelism = env.Metrics.Parallelism
	}
	if len(env.Stages) > 0 {
		ex.StageDurations = make(map[string]float64, len(env.Stages))
		for _, st := range env.Stages {
			if !st.NotRun && st.Key != "" && st.DurationMS > 0 {
				ex.StageDurations[st.Key] = st.DurationMS
			}
		}
	}
	return ex
}

func mergeAIEnvelopeIntoMetric(m *BenchMetric, ex aiEnvelopeExtras) {
	if m.CacheWriteTokensOp <= 0 {
		m.CacheWriteTokensOp = ex.CacheWriteTokens
	}
	if m.ReasoningTokensOp <= 0 {
		m.ReasoningTokensOp = ex.ReasoningTokens
	}
	if m.TTFTMsOp <= 0 {
		m.TTFTMsOp = ex.TTFTMs
	}
	if m.DecodeMsOp <= 0 {
		m.DecodeMsOp = ex.DecodeMs
	}
	if m.ToolWaitMsOp <= 0 {
		m.ToolWaitMsOp = ex.ToolWaitMs
	}
	if m.ParallelismOp <= 0 {
		m.ParallelismOp = ex.Parallelism
	}
	if len(m.StageDurationsMS) == 0 && len(ex.StageDurations) > 0 {
		m.StageDurationsMS = ex.StageDurations
	}
}

// DiffPromptPrefixFirstMutation finds the first byte and approximate token offset where two prompt prefixes diverge.
func DiffPromptPrefixFirstMutation(prev, curr string) (byteOffset, approxToken int, snippet string, mutated bool) {
	n := min(len(prev), len(curr))
	i := 0
	for i < n && prev[i] == curr[i] {
		i++
	}
	if i == len(prev) && i == len(curr) {
		return 0, 0, "", false
	}
	lo := max(0, i-16)
	hi := min(len(curr), i+32)
	return i, i / 4, strings.ReplaceAll(curr[lo:hi], "\n", " "), true
}

func analyzeAIProfile(rep *BenchReport, run BenchRun, opts BenchOptions) *AIProfileSummary {
	agg := aggregateAIMetrics(rep.Metrics)
	if !agg.hasSignal && len(run.PromptPrefixes) < 2 {
		return nil
	}
	out := &AIProfileSummary{
		CacheHitRatePct:   round2(agg.cacheHitPct),
		ReasoningTokensOp: round2(agg.reasoningTok),
		ReasoningRatioPct: round2(agg.reasoningPct),
	}
	applyAISpanShares(out, agg)
	applyAICacheAndROI(out, rep, run, opts)
	applyAIInsights(out, agg.stageCount)
	return out
}

type aiMetricAggregate struct {
	hasSignal    bool
	cacheHitPct  float64
	reasoningTok float64
	reasoningPct float64
	wallMs       float64
	ttftMs       float64
	decodeMs     float64
	toolMs       float64
	parallelism  float64
	stageCount   int
	stageTop     []string
}

func aggregateAIMetrics(metrics []BenchMetric) aiMetricAggregate {
	var inTok, outTok, cacheRead, cacheWrite, reasonTok float64
	var wallMs, ttftMs, decodeMs, toolMs, parSum float64
	var parCount int
	stageTotals := map[string]float64{}
	for _, m := range metrics {
		inTok += m.InputTokensOp
		outTok += m.OutputTokensOp
		cacheRead += m.CacheReadTokensOp
		cacheWrite += m.CacheWriteTokensOp
		reasonTok += m.ReasoningTokensOp
		wallMs += m.NsPerOp / 1e6
		ttftMs += m.TTFTMsOp
		decodeMs += m.DecodeMsOp
		toolMs += m.ToolWaitMsOp
		if m.ParallelismOp > 0 {
			parSum += m.ParallelismOp
			parCount++
		}
		for k, d := range m.StageDurationsMS {
			stageTotals[k] += d
		}
	}
	agg := aiMetricAggregate{
		wallMs: wallMs, ttftMs: ttftMs, decodeMs: decodeMs, toolMs: toolMs,
		reasoningTok: reasonTok, stageCount: len(stageTotals),
	}
	if totalIn := inTok + cacheRead + cacheWrite; totalIn > 0 {
		agg.hasSignal = true
		agg.cacheHitPct = cacheRead / totalIn * 100
	}
	if outTok > 0 && reasonTok > 0 {
		agg.hasSignal = true
		agg.reasoningPct = reasonTok / outTok * 100
	}
	if ttftMs > 0 || decodeMs > 0 || toolMs > 0 {
		agg.hasSignal = true
	}
	if parCount > 0 {
		agg.hasSignal = true
		agg.parallelism = parSum / float64(parCount)
	} else if len(stageTotals) > 0 && wallMs > 0 {
		agg.hasSignal = true
		agg.parallelism, agg.stageTop = summarizeStageParallelism(stageTotals, wallMs)
	}
	return agg
}

func summarizeStageParallelism(stages map[string]float64, wallMs float64) (float64, []string) {
	type pair struct {
		key string
		ms  float64
	}
	var list []pair
	var sum float64
	for k, ms := range stages {
		sum += ms
		list = append(list, pair{key: k, ms: ms})
	}
	slices.SortFunc(list, func(a, b pair) int {
		if a.ms != b.ms {
			if a.ms > b.ms {
				return -1
			}
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
	top := make([]string, 0, min(3, len(list)))
	for _, p := range list[:min(3, len(list))] {
		top = append(top, fmt.Sprintf("%s (%.1fms)", p.key, p.ms))
	}
	return round2(sum / max(0.01, wallMs)), top
}

func applyAISpanShares(out *AIProfileSummary, agg aiMetricAggregate) {
	if agg.parallelism > 0 {
		out.WorkflowParallelism = round2(agg.parallelism)
		out.CriticalStages = agg.stageTop
	}
	if agg.wallMs <= 0 || (agg.ttftMs == 0 && agg.decodeMs == 0 && agg.toolMs == 0) {
		return
	}
	out.PrefillSharePct = round2(agg.ttftMs / agg.wallMs * 100)
	out.DecodeSharePct = round2(agg.decodeMs / agg.wallMs * 100)
	out.ToolWaitSharePct = round2(agg.toolMs / agg.wallMs * 100)
	orch := max(0, agg.wallMs-agg.ttftMs-agg.decodeMs-agg.toolMs)
	out.OrchestratorSharePct = round2(orch / agg.wallMs * 100)
}

func applyAICacheAndROI(out *AIProfileSummary, rep *BenchReport, run BenchRun, opts BenchOptions) {
	if out.ReasoningRatioPct > 65 {
		out.ReasoningBloatAlert = true
	}
	if len(run.PromptPrefixes) >= 2 {
		if off, tok, snip, mutated := DiffPromptPrefixFirstMutation(run.PromptPrefixes[0], run.PromptPrefixes[1]); mutated {
			out.CacheBustDetected = true
			out.CacheBustHint = fmt.Sprintf("prefix mutated at byte %d (~tok %d): %q", off, tok, snip)
		}
	}
	if base := comparisonBase(run, opts, rep.Suite); len(base) > 0 {
		baseAgg := aggregateAIMetrics(base)
		if baseAgg.cacheHitPct > 0 {
			out.BaseCacheHitRatePct = round2(baseAgg.cacheHitPct)
			out.CacheDeltaPct = round2(out.CacheHitRatePct - out.BaseCacheHitRatePct)
			if out.CacheDeltaPct <= -15 {
				out.CacheBustDetected = true
				if out.CacheBustHint == "" {
					out.CacheBustHint = fmt.Sprintf("cache hit rate dropped %.1f%% -> %.1f%%", out.BaseCacheHitRatePct, out.CacheHitRatePct)
				}
			}
		}
		computeSpeculativeROI(out, base, rep.Metrics)
	}
	if !out.CacheBustDetected && opts.Count >= 2 && hasWarmCacheDrop(rep.Metrics) {
		out.CacheBustDetected = true
		out.CacheBustHint = "cache_read_tokens dropped across consecutive samples (warm prefix invalidated)"
	}
}

func hasWarmCacheDrop(metrics []BenchMetric) bool {
	for _, m := range metrics {
		if len(m.SamplesCacheRead) >= 2 && m.SamplesCacheRead[0] > 0 && m.SamplesCacheRead[len(m.SamplesCacheRead)-1] < m.SamplesCacheRead[0]*0.5 {
			return true
		}
	}
	return false
}

func computeSpeculativeROI(out *AIProfileSummary, base, head []BenchMetric) {
	var baseMs, headMs, baseTok, headTok float64
	for _, m := range base {
		baseMs += m.NsPerOp / 1e6
		baseTok += m.TokensPerOp
	}
	for _, m := range head {
		headMs += m.NsPerOp / 1e6
		headTok += m.TokensPerOp
	}
	savedMs := baseMs - headMs
	extraTok := headTok - baseTok
	if savedMs > 0 && extraTok > 0 {
		out.SpeculativeROIMsPer1K = round2(savedMs / (extraTok / 1000))
	}
}

func applyAIInsights(out *AIProfileSummary, stageCount int) {
	if out.CacheBustDetected {
		out.Insights = append(out.Insights, "cache bust ("+out.CacheBustHint+"): hoist static instructions and sorted tool schemas above dynamic timestamps/IDs")
	}
	if out.ReasoningBloatAlert {
		out.Insights = append(out.Insights, fmt.Sprintf("reasoning bloat (%.1f%% of output tokens): bound output schema or lower reasoning effort on deterministic stages", out.ReasoningRatioPct))
	}
	if stageCount >= 3 && out.WorkflowParallelism > 0 && out.WorkflowParallelism < 1.3 {
		out.Insights = append(out.Insights, fmt.Sprintf("low DAG parallelism (%.2fx across %d stages): widen coarse owns globs, use reads/owns RW leases, or hedge stragglers", out.WorkflowParallelism, stageCount))
	}
}

func buildProfileCards(dig *ProfileDigest, ai *AIProfileSummary, cp *CherryPickSummary) []string {
	cards := []string{}
	if dig != nil {
		if dig.BottleneckClass != "" {
			cards = append(cards, fmt.Sprintf("class: %s (jitter=%.2fx)", dig.BottleneckClass, dig.TailJitterRatio))
		}
		for _, h := range dig.CPUHotspots[:min(3, len(dig.CPUHotspots))] {
			cards = append(cards, "cpu: "+h)
		}
		for _, h := range dig.AllocHotspots[:min(3, len(dig.AllocHotspots))] {
			cards = append(cards, "alloc: "+h)
		}
		for _, h := range dig.DiffHotspots[:min(3, len(dig.DiffHotspots))] {
			cards = append(cards, "pprof_diff: "+h)
		}
		for _, h := range dig.CompilerHints[:min(4, len(dig.CompilerHints))] {
			cards = append(cards, "compiler: "+h)
		}
		for _, t := range dig.SuggestedTactics[:min(3, len(dig.SuggestedTactics))] {
			cards = append(cards, "tactic: "+t)
		}
	}
	if ai != nil {
		cards = append(cards, fmt.Sprintf("ai: cache_hit=%.1f%% reasoning=%.1f%% parallelism=%.2fx", ai.CacheHitRatePct, ai.ReasoningRatioPct, ai.WorkflowParallelism))
		for _, ins := range ai.Insights {
			cards = append(cards, "ai_insight: "+ins)
		}
	}
	if cp != nil && cp.Recommendation != "" {
		cards = append(cards, "cherry_pick: "+cp.Recommendation)
	}
	return cards
}
