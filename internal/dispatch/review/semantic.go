package review

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dbsqlx"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/semroute"
)

const (
	reviewEmbedProbeTimeout  = 120 * time.Millisecond
	reviewEmbedCallTimeout   = 500 * time.Millisecond
	defaultSemanticPairMin   = 0.12
	defaultSemanticDedupeMin = 0.88
)

var (
	reviewEmbedOnce   sync.Once
	reviewServerEmbed dbsqlx.Embedder
)

type scoredPair struct {
	pair  indexPair
	score float64
}

func cachedServerEmbedder(ctx context.Context) dbsqlx.Embedder {
	reviewEmbedOnce.Do(func() {
		probeCtx, cancel := context.WithTimeout(ctx, reviewEmbedProbeTimeout)
		defer cancel()
		if emb, _, ok := dbsqlx.ProbeLocalEmbedder(probeCtx); ok {
			reviewServerEmbed = emb
		}
	})
	return reviewServerEmbed
}

func embedFindings(ctx context.Context, findings []subagents.Finding) [][]float32 {
	texts := make([]string, len(findings))
	for i, f := range findings {
		texts[i] = strings.TrimSpace(f.Claim)
	}
	if emb := cachedServerEmbedder(ctx); emb != nil {
		callCtx, cancel := context.WithTimeout(ctx, reviewEmbedCallTimeout)
		vecs, err := emb.EmbedBatch(callCtx, texts)
		cancel()
		if err == nil && allNonEmptyVecs(vecs, len(findings)) {
			return vecs
		}
	}
	t, err := semroute.Shared(semroute.DefaultPath(paths.StateDir()))
	if err != nil || t == nil {
		return nil
	}
	vecs := make([][]float32, len(texts))
	for i, text := range texts {
		v := t.Embed(text)
		if len(v) == 0 {
			return nil
		}
		vecs[i] = v
	}
	return vecs
}

func allNonEmptyVecs(vecs [][]float32, want int) bool {
	if len(vecs) != want {
		return false
	}
	for _, v := range vecs {
		if len(v) == 0 {
			return false
		}
	}
	return true
}

// prefilterDedupePairs ranks same-file pairs by cosine, auto-dropping near-identical claims and skipping unrelated
// pairs before querying Jev. Fails open to buildPairs whenever embeddings are unavailable.
func prefilterDedupePairs(ctx context.Context, contract jev.Contract, g fileGroup) ([]indexPair, []int) {
	vecs := embedFindings(ctx, g.findings)
	if len(vecs) != len(g.findings) {
		return buildPairs(len(g.findings), maxDedupePairs), nil
	}
	pairMin := contract.Threshold("semantic_pair_min", defaultSemanticPairMin)
	autoMin := contract.Threshold("semantic_dedupe_min", defaultSemanticDedupeMin)
	localDrop := make([]bool, len(g.findings))
	var autoDropped []int
	var scored []scoredPair
	for i := range len(g.findings) {
		if localDrop[i] {
			continue
		}
		for j := i + 1; j < len(g.findings); j++ {
			if localDrop[j] {
				continue
			}
			score := semroute.Cosine(vecs[i], vecs[j])
			if autoMin > 0 && score >= autoMin {
				localDrop[j] = true
				autoDropped = append(autoDropped, g.indices[j])
				continue
			}
			if pairMin > 0 && score < pairMin {
				continue
			}
			scored = append(scored, scoredPair{pair: indexPair{i: i, j: j}, score: score})
		}
	}
	return selectTopPairs(scored, maxDedupePairs), autoDropped
}

func selectTopPairs(scored []scoredPair, limit int) []indexPair {
	if len(scored) == 0 {
		return nil
	}
	slices.SortStableFunc(scored, func(a, b scoredPair) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.pair.i, b.pair.i), cmp.Compare(a.pair.j, b.pair.j))
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	out := make([]indexPair, len(scored))
	for i, s := range scored {
		out[i] = s.pair
	}
	slices.SortFunc(out, func(a, b indexPair) int {
		return cmp.Or(cmp.Compare(a.i, b.i), cmp.Compare(a.j, b.j))
	})
	return out
}
