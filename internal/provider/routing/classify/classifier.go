// Package classify supplies optional Jev classification and a deterministic, always-available heuristic.
package classify

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/route"
)

// Attempt makes fail-open behavior visible without exposing response bodies or credentials.
type Attempt struct {
	Backend string `json:"backend"`
	Outcome string `json:"outcome"`
}

// Verdict can be captured before planning by assigning Tier to the shared request's Overlay.Tier.
type Verdict struct {
	Tier       route.Tier         `json:"tier"`
	By         string             `json:"by"`
	Tried      []Attempt          `json:"tried"`
	Confidence float64            `json:"confidence,omitempty"`
	TopProb    float64            `json:"top_prob,omitempty"`
	Margin     float64            `json:"margin,omitempty"`
	Features   map[string]float64 `json:"features,omitempty"`
}

// Classifier always tries Jev before fast; nil Jev explicitly disables the optional network step.
type Classifier struct {
	jev *JevClient
}

// NewClassifier returns a Classifier wired to an optional JevClient.
func NewClassifier(jev *JevClient) *Classifier { return &Classifier{jev: jev} }

// Classify fails open on any Jev error, including cancellation, and never requires a running local model.
func (c *Classifier) Classify(ctx context.Context, task string) Verdict {
	out := Verdict{Tier: FastHeuristic(task), By: "fast"}
	if c == nil || c.jev == nil {
		out.Tried = []Attempt{
			{Backend: "jev", Outcome: "off"},
			{Backend: "fast", Outcome: "ok"},
		}
		return out
	}
	v, err := c.jev.ClassifyDetailed(ctx, task)
	if err != nil {
		out.Tried = []Attempt{
			{Backend: "jev", Outcome: "unavailable"},
			{Backend: "fast", Outcome: "ok"},
		}
		return out
	}
	if v.Accepted {
		return Verdict{
			Tier:       v.Tier,
			By:         "jev",
			Tried:      []Attempt{{Backend: "jev", Outcome: "ok"}},
			Confidence: v.Confidence,
			TopProb:    v.TopProb,
			Margin:     v.Margin,
			Features:   v.Features,
		}
	}
	out.Confidence = v.Confidence
	out.TopProb = v.TopProb
	out.Margin = v.Margin
	out.Features = v.Features
	out.Tried = []Attempt{
		{Backend: "jev", Outcome: "low_confidence"},
		{Backend: "fast", Outcome: "ok"},
	}
	return out
}

// FastHeuristic is pure; stronger signals precede short-task signals, so a short hard task stays hard.
func FastHeuristic(task string) route.Tier {
	text := strings.ToLower(strings.TrimSpace(task))
	if containsAny(text, []string{"frontier", "open problem", "novel algorithm", "research breakthrough"}) {
		return route.TierFrontier
	}
	if utf8.RuneCountInString(text) > 8000 || containsAny(text, []string{
		"architecture", "distributed system", "race condition", "deadlock", "formal proof", "redesign",
		"security audit", "root cause", "concurrency", "algorithmic complexity",
	}) {
		return route.TierDeep
	}
	if text == "" || utf8.RuneCountInString(text) > 1500 {
		return route.TierStandard
	}
	if containsAny(text, []string{"implement", "refactor", "integrate", "debug", "migration"}) {
		return route.TierStandard
	}
	if utf8.RuneCountInString(text) <= 160 || containsAny(text, []string{"typo", "formatting", "rename", "summarize"}) {
		return route.TierFast
	}
	return route.TierStandard
}

func containsAny(text string, signals []string) bool {
	for _, signal := range signals {
		if strings.Contains(text, signal) {
			return true
		}
	}
	return false
}
