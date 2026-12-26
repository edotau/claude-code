package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/proc"
)

var requiredDecisionContracts = []string{
	"routing",
	"skill_suggest",
	"memory_filter",
	"memory_capture",
	"review_verify",
	"handback_verify",
	"feedback_classify",
	"feedback_dedup",
}

// Decisions verifies embedded System One contracts and, when reachable, Open-Jev health and option-order stability.
func Decisions(endpoint string) Check {
	return DecisionsWithState(endpoint, "")
}

// DecisionsWithState checks embedded contracts and skips loopback probes while stateDir holds an active training lock.
func DecisionsWithState(endpoint, stateDir string) Check {
	return NewCheck("decisions", "decisions", func(ctx context.Context) []Finding {
		return CheckDecisionsInState(ctx, endpoint, stateDir)
	})
}

// CheckDecisions validates the embedded System One contracts and probes a loopback Open-Jev endpoint if running.
func CheckDecisions(ctx context.Context, endpoint string) []Finding {
	return CheckDecisionsInState(ctx, endpoint, "")
}

// CheckDecisionsInState validates embedded contracts and skips loopback probing when an active training hold exists.
func CheckDecisionsInState(ctx context.Context, endpoint, stateDir string) []Finding {
	reg, err := jev.LoadRegistry(assets.DecisionDefaults())
	if err != nil {
		return []Finding{finding(StatusFail, "embedded System One contracts invalid", err.Error(), "")}
	}
	if reg.Schema < 1 {
		return []Finding{finding(StatusFail, fmt.Sprintf("embedded System One schema %d < 1", reg.Schema), "", "")}
	}
	if missing := missingContracts(reg, requiredDecisionContracts); len(missing) > 0 {
		return []Finding{finding(StatusFail, "embedded System One contracts missing: "+strings.Join(missing, ", "), "", "")}
	}
	findings := []Finding{finding(
		StatusOK,
		fmt.Sprintf("%d embedded System One contracts valid (schema %d)", len(requiredDecisionContracts), reg.Schema),
		"",
		"",
	)}

	client, err := jev.NewClient(endpoint, 4*time.Second)
	if err != nil {
		return append(findings, finding(StatusFail, "invalid System One endpoint", err.Error(), ""))
	}
	if holdPath := proc.TrainingHoldPath(stateDir); holdPath != "" {
		if hold, active := proc.ActiveTrainingHold(holdPath); active {
			return append(findings, finding(
				StatusSkip,
				"System One loopback paused for active training ("+hold.Summary()+")",
				holdPath,
				"",
			))
		}
	}
	health, err := client.Health(ctx)
	if err != nil {
		return append(findings, finding(StatusSkip, "open-jev-serve not running on loopback", err.Error(), ""))
	}
	return append(findings, checkDecisionStability(ctx, client, reg, health.Model))
}

func missingContracts(reg *jev.Registry, required []string) []string {
	var missing []string
	for _, name := range required {
		if _, ok := reg.Contracts[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

func checkDecisionStability(ctx context.Context, client *jev.Client, reg *jev.Registry, model string) Finding {
	tierQ, ok := reg.Contracts["routing"].Question("tier")
	if !ok {
		return finding(StatusWarn, "routing.tier question missing from embedded contracts", "", "")
	}
	baseQs := map[string]jev.Question{"tier": tierQ}
	permQs := map[string]jev.Question{"tier": jev.PermuteChoice(tierQ)}
	if catQ, okCat := reg.Contracts["feedback_classify"].Question("category"); okCat {
		baseQs["category"] = catQ
		permQs["category"] = jev.PermuteChoice(catQ)
	}
	state := map[string]any{
		"task":   "Fix a typo in README.md",
		"prompt": "Fix a typo in README.md",
		"note": map[string]any{
			"name":        "feedback-three-round-cap",
			"description": "Cap code reviews at 3 rounds and defer remaining non-bug findings to techdebt",
			"body":        "After 3 review rounds only CRITICAL and concrete bugs block; defer remaining findings.",
		},
	}
	start := time.Now()
	resp1, err := client.Ask(ctx, jev.Request{State: state, Questions: baseQs})
	if err != nil {
		return finding(StatusWarn, "System One baseline probe failed", err.Error(), "")
	}
	first := time.Since(start)
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < first*5/4 {
		return finding(StatusSkip,
			fmt.Sprintf("System One answered in %dms; option order not checked: too slow for a second probe in the time limit",
				first.Milliseconds()), "", "")
	}
	resp2, err := client.Ask(ctx, jev.Request{State: state, Questions: permQs})
	if err != nil {
		return finding(StatusWarn, "System One permuted probe failed", err.Error(), "")
	}
	elapsedMS := time.Since(start).Milliseconds()
	if model == "" {
		model = resp1.Model
	}
	return evaluateStabilityAnswers(model, elapsedMS, resp1.Answers, resp2.Answers)
}

func evaluateStabilityAnswers(model string, elapsedMS int64, a1Map, a2Map map[string]jev.Answer) Finding {
	ans1, ok1 := a1Map["tier"]
	ans2, ok2 := a2Map["tier"]
	if !ok1 || !ok2 || ans1.Choice == "" || ans2.Choice == "" {
		return finding(StatusWarn, "System One response missing tier choice", "", "")
	}
	if ans1.Choice != ans2.Choice {
		return finding(StatusWarn,
			fmt.Sprintf("model %s choice flipped on option permutation (%s vs %s, %dms)", model, ans1.Choice, ans2.Choice, elapsedMS),
			"", "")
	}
	if c1, okC1 := a1Map["category"]; okC1 && c1.Choice != "" {
		if c2, okC2 := a2Map["category"]; okC2 && c2.Choice != "" && c1.Choice != c2.Choice {
			return finding(StatusWarn,
				fmt.Sprintf("model %s feedback_classify flipped on option permutation (%s vs %s, %dms)",
					model, c1.Choice, c2.Choice, elapsedMS), "", "")
		}
	}
	return finding(StatusOK,
		fmt.Sprintf("model %s chose %s (p=%.2f, margin=%.2f, %dms): consistent across option permutation",
			model, ans1.Choice, ans1.TopProb(), ans1.Margin(), elapsedMS), "", "")
}
