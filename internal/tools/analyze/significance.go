package analyze

import (
	"math"
	"sort"
)

const (
	minSignificanceSamples = 4
	maxExactSamples        = 20
)

// mannWhitneyP is the two-sided Mann-Whitney U p-value for a against b, or -1 with fewer than 4 samples a side.
func mannWhitneyP(a, b []float64) float64 {
	if len(a) < minSignificanceSamples || len(b) < minSignificanceSamples {
		return -1
	}
	u, ties := mannWhitneyU(a, b)
	if len(ties) == 0 && len(a) <= maxExactSamples && len(b) <= maxExactSamples {
		return exactMannWhitneyP(len(a), len(b), u)
	}
	return normalMannWhitneyP(len(a), len(b), u, ties)
}

func mannWhitneyU(a, b []float64) (float64, []int) {
	type obs struct {
		v     float64
		fromA bool
	}
	all := make([]obs, 0, len(a)+len(b))
	for _, v := range a {
		all = append(all, obs{v, true})
	}
	for _, v := range b {
		all = append(all, obs{v, false})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v < all[j].v })
	var rankA float64
	var ties []int
	for i := 0; i < len(all); {
		j := i
		for j < len(all) && all[j].v == all[i].v {
			j++
		}
		rank := float64(i+j+1) / 2
		for k := i; k < j; k++ {
			if all[k].fromA {
				rankA += rank
			}
		}
		if j-i > 1 {
			ties = append(ties, j-i)
		}
		i = j
	}
	n := float64(len(a))
	return rankA - n*(n+1)/2, ties
}

func exactMannWhitneyP(n, m int, u float64) float64 {
	maxU := n * m
	prev := make([][]float64, m+1)
	for j := range prev {
		prev[j] = make([]float64, maxU+1)
		prev[j][0] = 1
	}
	for i := 1; i <= n; i++ {
		curr := make([][]float64, m+1)
		curr[0] = make([]float64, maxU+1)
		curr[0][0] = 1
		for j := 1; j <= m; j++ {
			curr[j] = make([]float64, maxU+1)
			for k := 0; k <= i*j; k++ {
				curr[j][k] = curr[j-1][k]
				if k >= j {
					curr[j][k] += prev[j][k-j]
				}
			}
		}
		prev = curr
	}
	dist := prev[m]
	var total, below, above float64
	k := int(math.Round(u))
	for x, c := range dist {
		total += c
		if x <= k {
			below += c
		}
		if x >= k {
			above += c
		}
	}
	return math.Min(1, 2*math.Min(below, above)/total)
}

func normalMannWhitneyP(n, m int, u float64, ties []int) float64 {
	fn, fm := float64(n), float64(m)
	big := fn + fm
	var tieSum float64
	for _, t := range ties {
		ft := float64(t)
		tieSum += ft*ft*ft - ft
	}
	variance := fn * fm / 12 * ((big + 1) - tieSum/(big*(big-1)))
	if variance <= 0 {
		return 1
	}
	z := math.Max(0, math.Abs(u-fn*fm/2)-0.5) / math.Sqrt(variance)
	return math.Min(1, math.Erfc(z/math.Sqrt2))
}

// geomeanRatioBPS is the geometric mean of head/base over positive pairs, in basis points from 1.
func geomeanRatioBPS(base, head []float64) int {
	var logSum float64
	var n int
	for i := range min(len(base), len(head)) {
		if base[i] > 0 && head[i] > 0 {
			logSum += math.Log(head[i] / base[i])
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return int(math.Round((math.Exp(logSum/float64(n)) - 1) * 10000))
}
