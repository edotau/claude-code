// Package classify supplies optional Jev classification and a deterministic, always-available heuristic.
package classify

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/semroute"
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

// Classifier always tries Jev before semantic/fast; nil Jev disables the optional network step.
type Classifier struct {
	jev *JevClient
	sem *semroute.Table
}

// NewClassifier returns a Classifier wired to an optional JevClient.
func NewClassifier(jev *JevClient) *Classifier { return &Classifier{jev: jev} }

// WithSemantic attaches a static embedding table to replace the keyword fallback when Jev is unavailable or unsure.
func (c *Classifier) WithSemantic(t *semroute.Table) *Classifier {
	if c == nil {
		return &Classifier{sem: t}
	}
	c.sem = t
	return c
}

// Classify fails open on any Jev error, including cancellation, and never requires a running local model.
func (c *Classifier) Classify(ctx context.Context, task string) Verdict {
	if c == nil || c.jev == nil {
		return fallbackVerdict(c, task, "off", JevVerdict{})
	}
	v, err := c.jev.ClassifyDetailed(ctx, task)
	if err != nil {
		return fallbackVerdict(c, task, "unavailable", JevVerdict{})
	}
	if v.Accepted {
		return Verdict{
			Tier: v.Tier, By: "jev",
			Tried:      []Attempt{{Backend: "jev", Outcome: "ok"}},
			Confidence: v.Confidence, TopProb: v.TopProb, Margin: v.Margin, Features: v.Features,
		}
	}
	return fallbackVerdict(c, task, "low_confidence", v)
}

func fallbackVerdict(c *Classifier, task, jevOutcome string, jv JevVerdict) Verdict {
	out := Verdict{
		Tier: FastHeuristic(task), By: "fast",
		Confidence: jv.Confidence, TopProb: jv.TopProb, Margin: jv.Margin, Features: jv.Features,
	}
	fb := Attempt{Backend: "fast", Outcome: "ok"}
	if c != nil && c.sem != nil {
		sv, semTier, semFallback := classifyTierSemantic(c.sem, task)
		if (sv.Kind == semroute.VerdictConfident || semFallback) && semTier.Valid() {
			out.Tier, out.By = semTier, "semantic"
			if jevOutcome != "low_confidence" {
				out.Confidence, out.TopProb, out.Margin = sv.Score, sv.Score, sv.Margin
			}
			fb = Attempt{Backend: "semantic", Outcome: "ok"}
		}
	}
	out.Tried = []Attempt{{Backend: "jev", Outcome: jevOutcome}, fb}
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
