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
