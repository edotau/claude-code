package review

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestJudgeNotRunIsolation(t *testing.T) {
	judged := subagents.ReviewerRun{Status: status.ReviewerJudged}
	notRun := subagents.ReviewerRun{Status: status.ReviewerNotRun}
	cases := []struct {
		name       string
		runs       []subagents.ReviewerRun
		severity   status.Severity
		resolution status.Resolution
		want       status.ReviewVerdict
	}{
		{"no reviewers", nil, "", "", status.ReviewUnjudged},
		{"none judged", []subagents.ReviewerRun{notRun, notRun}, "", "", status.ReviewUnjudged},
		{"missing last", []subagents.ReviewerRun{judged, notRun}, "", "", status.ReviewUnjudged},
		{"missing first", []subagents.ReviewerRun{notRun, judged}, "", "", status.ReviewUnjudged},
		{"invalid status", []subagents.ReviewerRun{judged, {}}, "", "", status.ReviewUnjudged},
		{"clean complete", []subagents.ReviewerRun{judged, judged}, "", "", status.ReviewShip},
		{"at bar", []subagents.ReviewerRun{judged}, status.SeverityMedium, status.ResolutionOpen, status.ReviewFixRequired},
		{"above bar", []subagents.ReviewerRun{judged}, status.SeverityHigh, status.ResolutionOpen, status.ReviewFixRequired},
		{"critical", []subagents.ReviewerRun{judged}, status.SeverityCritical, status.ResolutionOpen, status.ReviewFixRequired},
		{"finding wins", []subagents.ReviewerRun{judged, notRun}, status.SeverityMedium, status.ResolutionOpen, status.ReviewFixRequired},
		{"finding without reviewers", nil, status.SeverityHigh, status.ResolutionOpen, status.ReviewFixRequired},
		{"below bar", []subagents.ReviewerRun{judged}, status.SeverityLow, status.ResolutionOpen, status.ReviewShip},
		{"resolved", []subagents.ReviewerRun{judged}, status.SeverityHigh, status.ResolutionFix, status.ReviewShip},
		{"resolved but incomplete", []subagents.ReviewerRun{judged, notRun}, status.SeverityHigh, status.ResolutionFix, status.ReviewUnjudged},
		{"low but incomplete", []subagents.ReviewerRun{judged, notRun}, status.SeverityLow, status.ResolutionOpen, status.ReviewUnjudged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			round := subagents.ReviewRound{Reviewers: tc.runs}
			if tc.severity != "" {
				round.Findings = []subagents.Finding{{Severity: tc.severity, Resolution: tc.resolution}}
			}
			if got := judge(round, status.SeverityMedium); got != tc.want {
				t.Fatalf("judge = %q, want %q", got, tc.want)
			}
		})
	}
}
