package launch

import "github.com/edotau/claude-code/internal/core/route"

// qwenWiring points Qwen Code's OpenAI auth at the route; QWEN_OAUTH would win over it, so a parent's value is unset.
func qwenWiring(r route.Resolved, a Access) wiring {
	return wiring{
		vars: []envVar{
			{"OPENAI_BASE_URL", AgentEndpoint(r, a)}, {"OPENAI_API_KEY", a.Token}, {"OPENAI_MODEL", string(r.Model)},
		},
		unset: []string{"QWEN_OAUTH", "OPENAI_WIRE_API"},
	}
}
