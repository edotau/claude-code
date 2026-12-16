package launch

import "github.com/edotau/claude-code/internal/core/route"

// qwenWiring points Qwen Code's OpenAI auth at the route; routeOverrides drops the QWEN_OAUTH that would outrank it.
func qwenWiring(r route.Resolved, a Access) wiring {
	return wiring{vars: []envVar{
		{"OPENAI_BASE_URL", AgentEndpoint(r, a)}, {"OPENAI_API_KEY", a.Token}, {"OPENAI_MODEL", string(r.Model)},
	}}
}
