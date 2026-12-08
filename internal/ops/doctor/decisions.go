package doctor

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/jev"
)

var requiredDecisionContracts = []string{
	"routing",
	"skill_suggest",
	"memory_filter",
	"memory_capture",
	"review_verify",
	"handback_verify",
}

// Decisions verifies embedded System One contracts and, when reachable, Open-Jev health and option-order stability.
func Decisions(endpoint string) Check {
	return NewCheck("decisions", "decisions", func(ctx context.Context) []Finding {
		return CheckDecisions(ctx, endpoint)
	})
}

// CheckDecisions validates the embedded System One contracts and probes a loopback Open-Jev endpoint if running.
func CheckDecisions(ctx context.Context, endpoint string) []Finding {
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

	client, err := jev.NewClient(endpoint, 2*time.Second)
	if err != nil {
		return append(findings, finding(StatusFail, "invalid System One endpoint", err.Error(), ""))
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
	state := map[string]any{
		"task":   "Fix a typo in README.md",
		"prompt": "Fix a typo in README.md",
	}
	start := time.Now()
	resp1, err := client.Ask(ctx, jev.Request{State: state, Questions: map[string]jev.Question{"tier": tierQ}})
	if err != nil {
		return finding(StatusWarn, "System One baseline probe failed", err.Error(), "")
	}
	resp2, err := client.Ask(ctx, jev.Request{State: state, Questions: map[string]jev.Question{"tier": jev.PermuteChoice(tierQ)}})
	if err != nil {
		return finding(StatusWarn, "System One permuted probe failed", err.Error(), "")
	}
	elapsedMS := time.Since(start).Milliseconds()
	if model == "" {
		model = resp1.Model
	}
	ans1, ok1 := resp1.Answers["tier"]
	ans2, ok2 := resp2.Answers["tier"]
	if !ok1 || !ok2 || ans1.Choice == "" || ans2.Choice == "" {
		return finding(StatusWarn, "System One response missing tier choice", "", "")
	}
	if ans1.Choice != ans2.Choice {
		return finding(
			StatusWarn,
			fmt.Sprintf("model %s choice flipped on option permutation (%s vs %s, %dms)", model, ans1.Choice, ans2.Choice, elapsedMS),
			"",
			"",
		)
	}
	return finding(
		StatusOK,
		fmt.Sprintf("model %s chose %s (p=%.2f, margin=%.2f, %dms): consistent across option permutation",
			model, ans1.Choice, ans1.TopProb(), ans1.Margin(), elapsedMS),
		"",
		"",
	)
}
