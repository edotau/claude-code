package pattern

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type tourneyScore struct {
	Score int    `json:"score"`
	Name  string `json:"name"`
}

func TestTournamentPicksJudgeWinnerWithOverlappingOwns(t *testing.T) {
	r := newPatternTestRunner(t, func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		switch b.Goal {
		case "slow":
			out, _ := json.Marshal(tourneyScore{Score: 50, Name: "slow"})
			return subagents.Completion{Status: status.DispatchOK, Structured: out}, nil
		case "fast":
			out, _ := json.Marshal(tourneyScore{Score: 95, Name: "fast"})
			return subagents.Completion{Status: status.DispatchOK, Structured: out}, nil
		default:
			return subagents.Completion{Status: status.DispatchFailed, Error: "err"}, nil
		}
	})
	// All three candidates target the SAME file: allowed in Tournament because each runs in its own isolated lease.
	c0 := LeafWith[tourneyScore, tourneyScore](r, "slow", WithOwns("same.go"), WithBase("HEAD"))
	c1 := LeafWith[tourneyScore, tourneyScore](r, "fast", WithOwns("same.go"), WithBase("HEAD"))
	c2 := LeafWith[tourneyScore, tourneyScore](r, "broken", WithOwns("same.go"), WithBase("HEAD"))

	step, err := Tournament(r, TournamentOptions[tourneyScore]{
		Judge: func(_ context.Context, cands []Candidate[tourneyScore]) (int, error) {
			best := cands[0]
			for _, c := range cands[1:] {
				if c.Result.Output.Score > best.Result.Output.Score {
					best = c
				}
			}
			return best.Index, nil
		},
	}, c0, c1, c2)
	if err != nil {
		t.Fatal(err)
	}
	res, err := step.Run(t.Context(), Brief[tourneyScore]{})
	if err != nil || res.Status != status.ResultOK || res.Output.Name != "fast" {
		t.Fatalf("Tournament = (%+v, %v), want winner fast", res, err)
	}
	if len(res.Leaves) != 3 {
		t.Fatalf("Tournament leaves = %d, want 3 (all contestants audited)", len(res.Leaves))
	}
}
