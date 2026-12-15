package cli

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/review"
)

func TestReviewerTimeByLeadAgent(t *testing.T) {
	plan := func(agent route.AgentID) route.RoutePlan {
		return route.RoutePlan{Hops: []route.Hop{{Route: route.Resolved{Agent: agent}}}}
	}
	for _, tc := range []struct {
		name string
		plan route.RoutePlan
		want time.Duration
	}{
		{"opencode thinks for minutes before its first text", plan(route.AgentOpencode), 15 * time.Minute},
		{"gemini on a large shard was cut at three minutes", plan(route.AgentGemini), 15 * time.Minute},
		{"codex on a large shard gave its first text at 108 s", plan(route.AgentCodex), 15 * time.Minute},
		{"claude", plan(route.AgentClaude), 10 * time.Minute},
		{"no hop", route.RoutePlan{}, 10 * time.Minute},
	} {
		if got := review.ReviewerTime(tc.plan); got != tc.want {
			t.Errorf("%s: reviewerTime = %s, want %s", tc.name, got, tc.want)
		}
	}
}
