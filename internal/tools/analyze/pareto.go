package analyze

import (
	"fmt"
	"slices"
	"strings"
)

// CherryPickSummary separates Pareto-winning benchmarks and targets from no-op or dragging hunks for isolation.
type CherryPickSummary struct {
	ParetoWins     []string `json:"pareto_wins,omitempty"`
	MixedTradeoffs []string `json:"mixed_tradeoffs,omitempty"`
	NoOpOrDrag     []string `json:"noop_or_drag,omitempty"`
	KeepTargets    []string `json:"keep_targets,omitempty"`
	RevertTargets  []string `json:"revert_targets,omitempty"`
	Recommendation string   `json:"recommendation,omitempty"`
}

type axisRank struct {
	tag   string
	score func(BenchMetric) float64
}

func multiAxisHotspots(metrics []BenchMetric, limit int) []string {
	if len(metrics) == 0 || limit <= 0 {
		return []string{}
	}
	axes := []axisRank{
		{tag: "ns", score: func(m BenchMetric) float64 { return m.NsPerOp }},
		{tag: "bytes", score: func(m BenchMetric) float64 { return float64(m.BytesPerOp) }},
		{tag: "allocs", score: func(m BenchMetric) float64 { return float64(m.AllocsPerOp) }},
		{tag: "tokens", score: func(m BenchMetric) float64 { return m.TokensPerOp }},
	}
	ranked := make([][]int, len(axes))
	for a, ax := range axes {
		ranked[a] = sortIndicesByAxis(metrics, ax.score)
	}
	chosen, tags := selectRoundRobinHotspots(metrics, axes, ranked, limit)
	out := make([]string, 0, len(chosen))
	for _, idx := range chosen {
		out = append(out, formatMultiAxisHotspot(metrics[idx], tags[idx]))
	}
	return out
}

func sortIndicesByAxis(metrics []BenchMetric, score func(BenchMetric) float64) []int {
	var idx []int
	for i, m := range metrics {
		if score(m) > 0 {
			idx = append(idx, i)
		}
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		sa, sb := score(metrics[a]), score(metrics[b])
		if sa != sb {
			if sa > sb {
				return -1
			}
			return 1
		}
		return strings.Compare(metrics[a].Name, metrics[b].Name)
	})
	return idx
}

func selectRoundRobinHotspots(
	metrics []BenchMetric, axes []axisRank, ranked [][]int, limit int,
) ([]int, map[int][]string) {
	chosen := make([]int, 0, min(limit, len(metrics)))
	seen := make(map[int]bool, limit)
	tags := make(map[int][]string, limit)
	for pos := 0; len(chosen) < limit; pos++ {
		progressed := false
		for a, order := range ranked {
			if pos >= len(order) {
				continue
			}
			progressed = true
			idx := order[pos]
			tags[idx] = appendUniqueTag(tags[idx], axes[a].tag)
			if !seen[idx] && len(chosen) < limit {
				seen[idx] = true
				chosen = append(chosen, idx)
			}
		}
		if !progressed {
			break
		}
	}
	return chosen, tags
}

func appendUniqueTag(dst []string, tag string) []string {
	if slices.Contains(dst, tag) {
		return dst
	}
	return append(dst, tag)
}

func formatMultiAxisHotspot(m BenchMetric, tags []string) string {
	tagStr := ""
	if len(tags) > 0 {
		tagStr = " [" + strings.Join(tags, ",") + "]"
	}
	if m.TokensPerOp > 0 {
		return fmt.Sprintf("%s:%s%s (%.1f ns/op, %d B/op, %d allocs/op, %.1f tokens/op)",
			shortBenchTarget(m.Target), m.Name, tagStr, m.NsPerOp, m.BytesPerOp, m.AllocsPerOp, m.TokensPerOp)
	}
	return fmt.Sprintf("%s:%s%s (%.1f ns/op, %d B/op, %d allocs/op)",
		shortBenchTarget(m.Target), m.Name, tagStr, m.NsPerOp, m.BytesPerOp, m.AllocsPerOp)
}

func evaluatePairAxes(
	prev, curr BenchMetric, c BenchComparison, significant bool, opts BenchOptions,
) (allocsBPS int, improved, dragged []string, regressed bool) {
	allocsBPS = intDeltaBPS(prev.AllocsPerOp, curr.AllocsPerOp)
	bytesP := mannWhitneyP(prev.SamplesBytes, curr.SamplesBytes)
	bytesSignificant := bytesP < 0 || bytesP < significanceAlpha
	tokActive := opts.tracksTokens() && (prev.TokensPerOp > 0 || curr.TokensPerOp > 0)
	tokRegressed := tokActive && c.TokensDeltaBPS > opts.tokenRegressCap()
	regressed = (c.NsDeltaBPS > opts.MaxRegressBPS && significant) ||
		(c.BytesDeltaBPS > opts.MaxRegressBPS && bytesSignificant) ||
		allocsBPS > opts.MaxRegressBPS ||
		tokRegressed
	if c.NsDeltaBPS <= -opts.DeltaBPS && significant {
		improved = append(improved, "ns")
	} else if c.NsDeltaBPS > opts.DeltaBPS && c.NsDeltaBPS <= opts.MaxRegressBPS && significant {
		dragged = append(dragged, "ns")
	}
	if prev.BytesPerOp > 0 && c.BytesDeltaBPS <= -opts.DeltaBPS && bytesSignificant {
		improved = append(improved, "bytes")
	} else if prev.BytesPerOp > 0 && c.BytesDeltaBPS > opts.DeltaBPS && c.BytesDeltaBPS <= opts.MaxRegressBPS && bytesSignificant {
		dragged = append(dragged, "bytes")
	}
	if prev.AllocsPerOp > 0 && allocsBPS <= -opts.DeltaBPS {
		improved = append(improved, "allocs")
	} else if prev.AllocsPerOp > 0 && allocsBPS > opts.DeltaBPS && allocsBPS <= opts.MaxRegressBPS {
		dragged = append(dragged, "allocs")
	}
	if opts.tracksTokens() && prev.TokensPerOp > 0 && c.TokensDeltaBPS <= -opts.DeltaBPS {
		improved = append(improved, "tokens")
	} else if tokActive && c.TokensDeltaBPS > opts.DeltaBPS && c.TokensDeltaBPS <= opts.tokenRegressCap() {
		dragged = append(dragged, "tokens")
	}
	return allocsBPS, improved, dragged, regressed
}

func buildCherryPickSummary(comparisons []BenchComparison) *CherryPickSummary {
	if len(comparisons) == 0 {
		return nil
	}
	sum := &CherryPickSummary{}
	targetWins := map[string]int{}
	targetReg := map[string]int{}
	touchedTargets := map[string]bool{}
	for _, c := range comparisons {
		if !c.Touched {
			continue
		}
		touchedTargets[c.Target] = true
		label := shortBenchTarget(c.Target) + ":" + c.Name
		switch {
		case c.Class == "improved" && len(c.DraggedAxes) == 0:
			sum.ParetoWins = append(sum.ParetoWins, label+" [+"+strings.Join(c.ImprovedAxes, ",")+"]")
			targetWins[c.Target]++
		case c.Class == "improved":
			sum.MixedTradeoffs = append(sum.MixedTradeoffs, fmt.Sprintf("%s [+%s / drag:%s]",
				label, strings.Join(c.ImprovedAxes, ","), strings.Join(c.DraggedAxes, ",")))
			targetWins[c.Target]++
		default:
			sum.NoOpOrDrag = append(sum.NoOpOrDrag, fmt.Sprintf("%s (%s)", label, c.Class))
			if c.Class == "regressed" {
				targetReg[c.Target]++
			}
		}
	}
	if len(touchedTargets) == 0 {
		return nil
	}
	partitionCherryPickTargets(sum, touchedTargets, targetWins, targetReg)
	sum.Recommendation = cherryPickRecommendation(sum)
	return sum
}

func partitionCherryPickTargets(
	sum *CherryPickSummary, touched map[string]bool, wins, regs map[string]int,
) {
	for target := range touched {
		short := shortBenchTarget(target)
		if wins[target] > 0 && regs[target] == 0 {
			sum.KeepTargets = append(sum.KeepTargets, short)
		} else {
			sum.RevertTargets = append(sum.RevertTargets, short)
		}
	}
	slices.Sort(sum.KeepTargets)
	slices.Sort(sum.RevertTargets)
}

func cherryPickRecommendation(sum *CherryPickSummary) string {
	hasWin := len(sum.ParetoWins) > 0 || len(sum.MixedTradeoffs) > 0
	switch {
	case hasWin && len(sum.NoOpOrDrag) > 0:
		if len(sum.KeepTargets) > 0 && len(sum.RevertTargets) > 0 {
			return fmt.Sprintf("cherry-pick hunks for %s and revert no-op/dragging hunks in %s before committing",
				strings.Join(sum.KeepTargets, ","), strings.Join(sum.RevertTargets, ","))
		}
		return "cherry-pick/keep only the hunks driving pareto_wins and revert or isolate hunks touching noop_or_drag benchmarks"
	case len(sum.ParetoWins) > 0 && len(sum.MixedTradeoffs) == 0:
		return "clean Pareto improvement across touched benchmarks; safe to commit"
	case hasWin:
		return "mixed axis tradeoff; verify whether dragged axis comes from a separable hunk before committing"
	default:
		return "no axis improved past delta_bps; revert uncommitted edits or isolate the single best hunk"
	}
}
