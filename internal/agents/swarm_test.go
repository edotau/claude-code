package agents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

func TestExecuteSwarmWithHandlesContextCancellationWithoutPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	pending := []swarmPlanTask{
		{index: 0, key: "a", lens: "regression"},
		{index: 1, key: "b", lens: "security"},
		{index: 2, key: "c", lens: "reliability"},
	}
	out := make([]SwarmLeaf, len(pending))
	lim := parallel.NewAdaptiveLimiter(parallel.AdaptiveConfig{Min: 1, Initial: 1, Max: 1, Cooldown: -1})
	scaling := executeSwarmWith(ctx, lim, pending, out, func(_ context.Context, item swarmPlanTask) SwarmLeaf {
		cancel()
		return SwarmLeaf{Index: item.index, Key: item.key, Lens: item.lens, Status: status.DispatchOK}
	})
	if scaling == nil || scaling.Initial != 1 {
		t.Fatalf("scaling = %+v, want initial=1", scaling)
	}
	if out[0].Status != status.DispatchOK {
		t.Fatalf("first leaf status = %q, want ok", out[0].Status)
	}
	for i := 1; i < len(out); i++ {
		if out[i].Status != status.DispatchCanceled || out[i].ErrorKind != status.ErrCanceled {
			t.Fatalf("leaf %d = %+v, want canceled", i, out[i])
		}
	}
}

func TestExecuteSwarmWithAdaptiveThrottleBackoff(t *testing.T) {
	pending := make([]swarmPlanTask, 4)
	for i := range pending {
		pending[i] = swarmPlanTask{index: i, key: "t"}
	}
	out := make([]SwarmLeaf, len(pending))
	lim := parallel.NewAdaptiveLimiter(parallel.AdaptiveConfig{Min: 1, Initial: 4, Max: 4, Cooldown: -1})
	scaling := executeSwarmWith(t.Context(), lim, pending, out, func(_ context.Context, item swarmPlanTask) SwarmLeaf {
		time.Sleep(time.Millisecond)
		return SwarmLeaf{
			Index: item.index, Key: item.key, Status: status.DispatchFailed,
			ErrorKind: status.ErrRateLimit, Error: "429 too many requests",
		}
	})
	if scaling.Final >= scaling.Initial || scaling.Throttled == 0 {
		t.Fatalf("scaling after 429s = %+v, want backoff and throttled > 0", scaling)
	}
}

func TestExpandSwarmPresetsAndReadOnlyIsolation(t *testing.T) {
	rev, err := expandSwarmPreset(SwarmRequest{
		Preset:  PresetReviewSwarm,
		Intent:  "Add adaptive limiter",
		Context: "diff --git a/x.go b/x.go",
	})
	if err != nil || len(rev.Tasks) != 4 || rev.ReadOnly == nil || !*rev.ReadOnly {
		t.Fatalf("review-swarm preset = (%+v, %v)", rev, err)
	}
	for _, task := range rev.Tasks {
		plan, err := buildSwarmPlanTask(0, task.Key, "/repo", rev, task)
		if err != nil || !plan.readOnly || plan.role != subagents.RoleReviewer || plan.tools {
			t.Fatalf("review-swarm task %s plan = (%+v, %v), want readOnly reviewer tools=false", task.Key, plan, err)
		}
		if !strings.Contains(plan.prompt, "## Intent") || !strings.Contains(plan.prompt, "## Scope") {
			t.Fatalf("task %s missing shared intent/scope packet", task.Key)
		}
	}
	simp, err := expandSwarmPreset(SwarmRequest{Preset: "review-and-simplify", Context: "diff"})
	if err != nil || simp.Preset != PresetReviewSimplify || len(simp.Tasks) != 4 {
		t.Fatalf("review-simplify preset = (%+v, %v)", simp, err)
	}
	reusePlan, err := buildSwarmPlanTask(0, simp.Tasks[0].Key, "/repo", simp, simp.Tasks[0])
	if err != nil || !reusePlan.readOnly || !reusePlan.tools {
		t.Fatalf("reuse leaf = (%+v, %v), want readOnly=true tools=true", reusePlan, err)
	}
}

func TestCollectSwarmFindingsDeduplicatesAndOrdersBuckets(t *testing.T) {
	leaves := []SwarmLeaf{
		{
			Key: "regression", Lens: "regression", Status: status.DispatchOK,
			Handback: json.RawMessage(`{"findings":[` +
				`{"file":"a.go","line":10,"category":"regression","severity":"medium","confidence":"medium","issue":"nil deref"},` +
				`{"file":"a.go","line":11,"category":"regression","severity":"medium","confidence":"high","issue":"timeout leak"},` +
				`{"file":"b.go","line":40,"category":"security","severity":"low","confidence":"low","issue":"minor note"}` +
				`],"open_questions":["Confirm timeout default"]}`),
		},
		{
			Key: "reliability", Lens: "reliability", Status: status.DispatchOK,
			Handback: json.RawMessage(`{"findings":[` +
				`{"file":"a.go","line":12,"category":"regression","severity":"high","confidence":"high","issue":"nil deref","fix":"check nil"}` +
				`],"open_questions":["Confirm timeout default"]}`),
		},
	}
	rep := buildSwarmReport("", PresetReviewSwarm, leaves, nil)
	if len(rep.Findings) != 3 {
		t.Fatalf("findings = %+v, want 3 (deduplicated nil deref, preserved timeout leak and b.go)", rep.Findings)
	}
	if rep.Findings[0].Bucket != "fix_now" || rep.Findings[0].File != "a.go" || len(rep.Findings[0].Reviewers) != 2 {
		t.Fatalf("top finding = %+v, want fix_now a.go with 2 reviewers", rep.Findings[0])
	}
	if rep.Findings[1].Bucket != "fix_soon" || rep.Findings[1].Issue != "timeout leak" {
		t.Fatalf("second finding = %+v, want distinct timeout leak preserved", rep.Findings[1])
	}
	if rep.Findings[2].Bucket != "optional" || len(rep.OpenQuestions) != 1 {
		t.Fatalf("third finding / questions = (%+v, %v)", rep.Findings[2], rep.OpenQuestions)
	}
}
