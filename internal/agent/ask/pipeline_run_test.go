package ask

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/pipeline"
)

// A skill answer's trailing status object decides the outcome; a stage with onFail refuses an answer without one.
func TestAnswerOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		need         bool
		want         pipeline.Status
		wantErr      bool
	}{
		{"prose passes", "all good", false, pipeline.StatusPassed, false},
		{"prose with onFail is refused", "FIX REQUIRED", true, pipeline.StatusPassed, true},
		{"failed object", `notes {"status":"failed","findingsOpen":2}`, true, pipeline.StatusFailed, false},
		{"fenced object", "```json\n{\"status\": \"stopped\"}\n```", true, pipeline.StatusStopped, false},
		{"brace inside stopReason", `{"status":"failed","stopReason":"got {x"}`, true, pipeline.StatusFailed, false},
		{"mistyped field is no verdict", `{"status":"failed","findingsOpen":"two"}`, true, pipeline.StatusPassed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := answerOutcome(tc.answer, DispatchAnswer{}, tc.need)
			if out.Status != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("answerOutcome = %q, %v; want %q, error %v", out.Status, err, tc.want, tc.wantErr)
			}
		})
	}
}

// A repair's prompt carries the failed dispatch's answer; a read-only stage carries the Mode line the brief rules hold.
func TestSkillPromptCarriesFailedAnswersAndReadOnlyMode(t *testing.T) {
	failed := &pipeline.StageResult{StageID: "review", Dispatches: []pipeline.DispatchResult{
		{DispatchID: "a", Outcome: pipeline.StageOutcome{Status: pipeline.StatusFailed, Data: DispatchAnswer{Agent: "codex", Answer: "x.go:3 off by one"}}},
		{DispatchID: "b", Outcome: pipeline.StageOutcome{Status: pipeline.StatusPassed, Data: DispatchAnswer{Agent: "gemini", Answer: "clean"}}},
	}}
	repair := skillPrompt(pipeline.ExecRequest{Stage: pipeline.Stage{ID: "fix", Skill: "review-fix"}, Failed: failed}, "")
	if !strings.Contains(repair, "x.go:3 off by one") || strings.Contains(repair, "clean") || strings.Contains(repair, "Mode:") {
		t.Errorf("repair prompt = %q; want the failed answer only and no read-only mode", repair)
	}
	review := skillPrompt(pipeline.ExecRequest{Stage: pipeline.Stage{ID: "review", Skill: "evaluate-code", ReadOnly: true}}, "aaa..bbb")
	if !agent.IsReadOnlyReviewBrief(review) || !strings.Contains(review, "Scope: git diff aaa..bbb") {
		t.Errorf("read-only stage prompt is not a read-only review brief: %q", review)
	}
}
