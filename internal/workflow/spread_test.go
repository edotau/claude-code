package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type wavePayload struct {
	Items []string `json:"items"`
}

func mergePayloads(a, b wavePayload) (wavePayload, error) {
	return wavePayload{Items: append(append([]string(nil), a.Items...), b.Items...)}, nil
}

func newPatternTestRunner(t *testing.T, launch LaunchFunc) *Runner {
	t.Helper()
	r, err := New(Config{
		Slots:  4,
		Launch: launch,
		Lease:  func(_ context.Context, base string) (string, func(), error) { return "/tmp/wt-" + base, func() {}, nil },
		Diff:   func(_ context.Context, dir, base string) (string, error) { return "diff " + dir + " " + base, nil },
		CheckOwns: func(briefs []subagents.Brief) error {
			seen := map[string]bool{}
			for _, b := range briefs {
				if b.ReadOnly {
					continue
				}
				for _, p := range b.Owns {
					if seen[p] {
						return errors.New("overlap: " + p)
					}
					seen[p] = true
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestWavesThreadsOutputAndNextBaseAndChecksOwnsUpfront(t *testing.T) {
	var mu sync.Mutex
	var bases []string
	r := newPatternTestRunner(t, func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		mu.Lock()
		bases = append(bases, b.Base)
		mu.Unlock()
		var in wavePayload
		_ = json.Unmarshal(b.Input, &in)
		out, _ := json.Marshal(wavePayload{Items: append(in.Items, b.Goal)})
		return subagents.Completion{Status: status.DispatchOK, Structured: out}, nil
	})
	w1a := LeafWith[wavePayload, wavePayload](r, "w1a", WithOwns("a.go"), WithBase("rev0"))
	w1b := LeafWith[wavePayload, wavePayload](r, "w1b", WithOwns("b.go"), WithBase("rev0"))
	w2 := LeafWith[wavePayload, wavePayload](r, "w2", WithOwns("a.go"))

	// Overlap inside wave 1 must fail at construction, before any leaf runs.
	bad := LeafWith[wavePayload, wavePayload](r, "dup", WithOwns("a.go"))
	if _, err := Waves(r, WaveOptions[wavePayload]{FanOut: Options[wavePayload]{Merge: mergePayloads}},
		Wave[wavePayload]{Steps: []Step[wavePayload, wavePayload]{w1a, bad}}); err == nil {
		t.Fatal("Waves with overlapping owns in wave 0 succeeded, want error")
	}

	step, err := Waves(r, WaveOptions[wavePayload]{
		FanOut: Options[wavePayload]{Merge: mergePayloads},
		NextBase: func(_ context.Context, waveIdx int, _ Result[wavePayload]) (string, error) {
			return "rev-after-0", nil
		},
	},
		Wave[wavePayload]{Name: "w1", Steps: []Step[wavePayload, wavePayload]{w1a, w1b}},
		Wave[wavePayload]{Name: "w2", Steps: []Step[wavePayload, wavePayload]{w2}},
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := step.Run(t.Context(), Brief[wavePayload]{Brief: subagents.Brief{Base: "rev0"}, Input: wavePayload{Items: []string{"seed"}}})
	if err != nil || res.Status != status.ResultOK {
		t.Fatalf("Waves.Run = (%+v, %v), want ResultOK", res, err)
	}
	if len(res.Leaves) != 3 || !strings.Contains(strings.Join(res.Output.Items, ","), "w2") {
		t.Fatalf("Waves output/leaves = %+v / %d", res.Output, len(res.Leaves))
	}
	if bases[len(bases)-1] != "rev-after-0" {
		t.Fatalf("wave 2 base = %q, want rev-after-0 (bases=%v)", bases[len(bases)-1], bases)
	}
}

func TestFanOutBestEffortRespectsMinSuccessQuorum(t *testing.T) {
	r := newPatternTestRunner(t, func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
		if b.Goal == "fail" {
			return subagents.Completion{Status: status.DispatchFailed, Error: "boom"}, nil
		}
		out, _ := json.Marshal(wavePayload{Items: []string{b.Goal}})
		return subagents.Completion{Status: status.DispatchOK, Structured: out}, nil
	})
	okLeaf := LeafWith[wavePayload, wavePayload](r, "ok", WithReadOnly(), WithAgent(route.AgentClaude))
	failLeaf := LeafWith[wavePayload, wavePayload](r, "fail", WithReadOnly())

	fo, err := FanOut(r, Options[wavePayload]{Policy: BestEffort, MinSuccess: 1, Merge: mergePayloads}, okLeaf, failLeaf)
	if err != nil {
		t.Fatal(err)
	}
	res, err := fo.Run(t.Context(), Brief[wavePayload]{})
	if err != nil || res.Status != status.ResultPartial || len(res.Output.Items) != 1 {
		t.Fatalf("BestEffort(MinSuccess=1) = (%+v, %v), want partial with 1 item", res, err)
	}
	strict, err := FanOut(r, Options[wavePayload]{Policy: BestEffort, MinSuccess: 2, Merge: mergePayloads}, okLeaf, failLeaf)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := strict.Run(t.Context(), Brief[wavePayload]{})
	if err != nil || res2.Status != status.ResultFailed {
		t.Fatalf("BestEffort(MinSuccess=2) = (%+v, %v), want ResultFailed", res2, err)
	}
}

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
