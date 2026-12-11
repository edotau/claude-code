package spawn

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/jev"
)

const (
	handbackVerifyContract = "handback_verify"
	handbackPromptRunes    = 1500
	handbackMessageRunes   = 2500
	defaultRiskWarnMin     = 0.35
	claimsDoneMin          = 0.5
)

var loadHandbackContract = sync.OnceValues(func() (jev.Contract, error) {
	reg, err := jev.LoadRegistry(assets.DecisionDefaults())
	if err != nil {
		return jev.Contract{}, err
	}
	contract, ok := reg.Contracts[handbackVerifyContract]
	if !ok {
		return jev.Contract{}, fmt.Errorf("spawn: missing %q jev contract", handbackVerifyContract)
	}
	return contract, nil
})

// verifyHandback runs an advisory-only System One check on SubagentStop handbacks and fails open on any error.
func verifyHandback(ctx context.Context, client *jev.Client, agentType, prompt, message string) string {
	if client == nil || strings.TrimSpace(message) == "" {
		return ""
	}
	contract, err := loadHandbackContract()
	if err != nil {
		return ""
	}
	trimmedPrompt := truncateRunes(prompt, handbackPromptRunes)
	trimmedMsg := truncateRunes(message, handbackMessageRunes)
	briefState := map[string]any{"requirements": trimmedPrompt}
	handbackState := map[string]any{
		"summary":  trimmedMsg,
		"claims":   trimmedMsg,
		"evidence": trimmedMsg,
		"status":   "stop",
	}
	if at := strings.TrimSpace(agentType); at != "" {
		briefState["agent_type"] = at
		handbackState["agent_type"] = at
	}
	req := jev.Request{
		State: map[string]any{
			"brief":    briefState,
			"handback": handbackState,
		},
		Questions: contract.Questions,
	}
	resp, err := client.Ask(ctx, req)
	if err != nil {
		return ""
	}
	return evalHandbackAnswers(resp.Answers, contract.Threshold("risk_warn_min", defaultRiskWarnMin))
}

func evalHandbackAnswers(answers map[string]jev.Answer, riskWarnMin float64) string {
	claimsAns, ok := answers["claims_done"]
	if !ok || claimsAns.Noul < claimsDoneMin {
		return ""
	}
	evidAns, okEvid := answers["evidence_supports_claim"]
	reqAns, okReq := answers["requirements_covered"]
	if !okEvid || !okReq {
		return ""
	}
	evidSup := evidAns.Noul
	reqCov := reqAns.Noul
	risk := min(max(max(1-evidSup, 1-reqCov), 0), 1)
	if risk < riskWarnMin {
		return ""
	}
	reason := "done claim may lack verification evidence"
	if reqCov < evidSup {
		reason = "done claim may not cover all brief requirements"
	}
	return fmt.Sprintf(
		"Handback verification advisory (risk=%.2f, evidence_supports_claim=%.2f, requirements_covered=%.2f): %s. "+
			"This does not prevent stopping.",
		risk, evidSup, reqCov, reason,
	)
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}
