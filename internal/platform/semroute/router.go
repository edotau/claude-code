package semroute

import (
	"math"
	"slices"
)

// Route is one destination and its pre-computed unit vector.
type Route struct {
	Key string
	Vec []float32
}

// Scored is one route's cosine to the query.
type Scored struct {
	Key   string
	Score float64
}

// VerdictKind is the gate's routing decision over ranked cosine scores.
type VerdictKind uint8

const (
	VerdictNone VerdictKind = iota
	VerdictConfident
	VerdictUnsure
)

// Verdict carries the gate's decision along with the top key, score, and margin to second place.
type Verdict struct {
	Kind   VerdictKind
	Key    string
	Score  float64
	Margin float64
}

// Gate decides whether ranked cosine scores are below floor, confident enough to skip Jev, or unsure.
type Gate struct {
	SkipMax      float64
	ConfidentMin float64
	MarginMin    float64
}

// Decide evaluates scored (expected best-first) against g's skip, confidence, and margin thresholds.
func (g Gate) Decide(scored []Scored) Verdict {
	if len(scored) == 0 {
		return Verdict{Kind: VerdictNone}
	}
	top := scored[0]
	margin := top.Score
	if len(scored) > 1 {
		margin = top.Score - scored[1].Score
	}
	if g.SkipMax > 0 && top.Score < g.SkipMax {
		return Verdict{Kind: VerdictNone, Key: top.Key, Score: top.Score, Margin: margin}
	}
	if g.ConfidentMin > 0 && top.Score >= g.ConfidentMin && margin >= g.MarginMin {
		return Verdict{Kind: VerdictConfident, Key: top.Key, Score: top.Score, Margin: margin}
	}
	return Verdict{Kind: VerdictUnsure, Key: top.Key, Score: top.Score, Margin: margin}
}

// Cosine is the cosine similarity of two vectors; 0 when either is empty or zero or their widths differ.
func Cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// Rank scores every route against query, best first; ties keep the routes' order.
func Rank(query []float32, routes []Route) []Scored {
	out := make([]Scored, len(routes))
	for i, r := range routes {
		out[i] = Scored{Key: r.Key, Score: Cosine(query, r.Vec)}
	}
	slices.SortStableFunc(out, func(a, b Scored) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return 0
	})
	return out
}

// RankDistinct scores routes best-first and keeps only the highest-scoring exemplar per distinct Key.
func RankDistinct(query []float32, routes []Route) []Scored {
	ranked := Rank(query, routes)
	seen := make(map[string]bool, len(ranked))
	out := make([]Scored, 0, len(ranked))
	for _, s := range ranked {
		if !seen[s.Key] {
			seen[s.Key] = true
			out = append(out, s)
		}
	}
	return out
}
