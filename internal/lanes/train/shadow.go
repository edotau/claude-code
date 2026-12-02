package train

import (
	"context"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gitx"
)

// ShadowResult reports the comparison between v2 in-memory replay and a v1 landed commit.
type ShadowResult struct {
	Match     bool
	V2TreeOID string
	V1TreeOID string
	Conflict  bool
	Elapsed   time.Duration
	Err       error
}

// ShadowCompare replays baseOID..laneTipOID onto targetBeforeOID in memory and compares trees with v1LandedOID.
func ShadowCompare(ctx context.Context, mainDir, baseOID, targetBeforeOID, laneTipOID, v1LandedOID string) ShadowResult {
	start := time.Now()
	g := gitx.New(strings.TrimSpace(mainDir))
	v2Tip, conflict, err := replayInMemory(ctx, g, targetBeforeOID, baseOID, laneTipOID)
	if err != nil || conflict {
		return ShadowResult{
			Conflict: conflict,
			Elapsed:  time.Since(start),
			Err:      err,
		}
	}
	v2Tree, err := g.RevParse(ctx, v2Tip+"^{tree}")
	if err != nil {
		return ShadowResult{Elapsed: time.Since(start), Err: err}
	}
	v1Tree, err := g.RevParse(ctx, v1LandedOID+"^{tree}")
	if err != nil {
		return ShadowResult{V2TreeOID: v2Tree, Elapsed: time.Since(start), Err: err}
	}
	return ShadowResult{
		Match:     v2Tree == v1Tree,
		V2TreeOID: v2Tree,
		V1TreeOID: v1Tree,
		Elapsed:   time.Since(start),
	}
}
