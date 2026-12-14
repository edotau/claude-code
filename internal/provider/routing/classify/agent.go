package classify

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/semroute"
)

// DefaultAgentTimeout bounds System One roster classification so interactive hooks and dispatches fail open fast.
const DefaultAgentTimeout = 400 * time.Millisecond

var loadAgentContract = sync.OnceValues(func() (jev.Contract, error) {
	reg, err := jev.LoadRegistry(assets.DecisionDefaults())
	if err != nil {
		return jev.Contract{}, err
	}
	c, ok := reg.Contracts["agent_select"]
	if !ok {
		return jev.Contract{}, errors.New("jev: missing agent_select contract")
	}
	return c, nil
})

// AgentRequest is the lean structured state sent to the agent_select System One contract.
type AgentRequest struct {
	Prompt    string
	Role      string
	HostAgent string
	Files     []string
	Table     *semroute.Table
	AgentsDir string
}

// AgentVerdict holds the calibrated roster selection and advisory gates from agent_select.
type AgentVerdict struct {
	AgentType       string
	Agent           route.AgentID
	TopProb         float64
	Margin          float64
	NeedsSpecialist float64
	Accepted        bool
	Advisory        bool
}

// ClassifyAgent selects a roster agent type via loopback Open-Jev and fails open on any error or low confidence.
func ClassifyAgent(
	ctx context.Context, endpoint string, timeout time.Duration, req AgentRequest,
) (AgentVerdict, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return AgentVerdict{}, errors.New("classify: empty prompt")
	}
	contract, err := loadAgentContract()
	if err != nil {
		return AgentVerdict{}, err
	}
	if v, ok := ClassifyAgentSemantic(req); ok {
		return v, nil
	}
	client, err := jev.NewClient(cmp.Or(endpoint, DefaultJevEndpoint), cmp.Or(timeout, DefaultAgentTimeout))
	if err != nil {
		return AgentVerdict{}, err
	}
	state := map[string]any{"prompt": strings.TrimSpace(req.Prompt)}
	if role := strings.TrimSpace(req.Role); role != "" {
		state["role"] = role
	}
	if host := strings.TrimSpace(req.HostAgent); host != "" {
		state["host_agent"] = host
	}
	if len(req.Files) > 0 {
		state["files"] = req.Files
	}
	resp, err := client.Ask(ctx, jev.Request{State: state, Questions: contract.Questions})
	if err != nil {
		return AgentVerdict{}, err
	}
	return evaluateAgentContract(contract, resp)
}

func evaluateAgentContract(contract jev.Contract, resp jev.Response) (AgentVerdict, error) {
	ans, ok := resp.Answers["agent_type"]
	if !ok {
		return AgentVerdict{}, errors.New("jev response missing agent_type answer")
	}
	agentType, agent, ok := normalizeRosterType(ans.Choice)
	if !ok {
		return AgentVerdict{}, errors.New("jev returned unknown roster agent_type")
	}
	spec := resp.Answers["needs_specialist"].Noul
	topProb := ans.TopProb()
	margin := ans.Margin()
	specOK := spec >= contract.Threshold("needs_specialist_min", 0.7)
	marginOK := margin >= contract.Threshold("margin_min", 1.5)
	verdict := AgentVerdict{
		AgentType: agentType, Agent: agent, TopProb: topProb, Margin: margin, NeedsSpecialist: spec,
	}
	if specOK && marginOK && topProb >= contract.Threshold("choice_min_prob", 0.75) {
		verdict.Accepted = true
	}
	if specOK && marginOK && topProb >= contract.Threshold("advisory_min_prob", 0.8) {
		verdict.Advisory = true
	}
	return verdict, nil
}

func normalizeRosterType(raw string) (string, route.AgentID, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude":
		return "claude", route.AgentClaude, true
	case "codex":
		return "codex", route.AgentCodex, true
	case "copilot":
		return "copilot", route.AgentCopilot, true
	case "gemini":
		return "gemini", route.AgentGemini, true
	case "opencode":
		return "opencode", route.AgentOpencode, true
	case "explore":
		return "Explore", route.AgentClaude, true
	case "plan":
		return "Plan", route.AgentClaude, true
	default:
		return "", "", false
	}
}
