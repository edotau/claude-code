package launch

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// proxyProvider is the provider id the codex and opencode configs give the routed endpoint.
const proxyProvider = "claude-code"

type envVar struct{ name, value string }

// wiring is what a route adds to a launch: env to set, names to drop, and flags ahead of the passthrough args.
type wiring struct {
	vars  []envVar
	unset []string
	flags []string
}

// routeWiring maps a route onto the agent's own endpoint knobs; an own-login launch only picks the model.
func routeWiring(t Target, a Access) (wiring, error) {
	if !t.Routed() {
		// A shell left over from a routed session must not steer an own-login launch onto that route.
		return wiring{flags: ownLoginFlags(t.Agent, t.Model), unset: routeEnv[t.Agent]}, nil
	}
	r := t.Route
	model := string(r.Model)
	switch t.Agent {
	case route.AgentClaude:
		return claudeWiring(r, a), nil
	case route.AgentCodex:
		return wiring{vars: []envVar{{"OPENAI_API_KEY", a.Token}}, flags: codexFlags(openAIBase(r, a), model)}, nil
	case route.AgentCopilot:
		return wiring{vars: []envVar{
			{"COPILOT_PROVIDER_BASE_URL", openAIBase(r, a)}, {"COPILOT_PROVIDER_TYPE", "openai"},
			{"COPILOT_PROVIDER_WIRE_API", "completions"}, {"COPILOT_PROVIDER_MODEL_ID", model},
			{"COPILOT_PROVIDER_BEARER_TOKEN", a.Token},
		}}, nil
	case route.AgentGemini:
		return wiring{vars: []envVar{
			{"AGY_LLM_GATEWAY_URL", a.BaseURL}, {"AGY_LLM_GATEWAY_WIRE_PROTOCOL", string(route.WireGemini)},
			{"AGY_LLM_GATEWAY_MODELS", model}, {"AGY_LLM_GATEWAY_API_KEY", a.Token},
		}, flags: []string{"--model", model}}, nil
	case route.AgentOpencode:
		cfg, err := opencodeConfig(openAIBase(r, a), model)
		return wiring{vars: []envVar{{"OPENCODE_CONFIG_CONTENT", cfg}, {"OPENCODE_API_KEY", a.Token}}}, err
	}
	return wiring{}, fmt.Errorf("launch: unknown agent %q", t.Agent)
}

// routeEnv are the endpoint and credential names a routed launch sets for each agent.
var routeEnv = map[route.AgentID][]string{
	route.AgentClaude: {"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL"},
	route.AgentCodex: {"OPENAI_API_KEY"},
	route.AgentCopilot: {"COPILOT_PROVIDER_BASE_URL", "COPILOT_PROVIDER_TYPE", "COPILOT_PROVIDER_WIRE_API",
		"COPILOT_PROVIDER_MODEL_ID", "COPILOT_PROVIDER_BEARER_TOKEN"},
	route.AgentGemini: {"AGY_LLM_GATEWAY_URL", "AGY_LLM_GATEWAY_WIRE_PROTOCOL", "AGY_LLM_GATEWAY_MODELS",
		"AGY_LLM_GATEWAY_API_KEY"},
	route.AgentOpencode: {"OPENCODE_CONFIG_CONTENT", "OPENCODE_API_KEY"},
}

// claudeWiring sends x-api-key only to Anthropic's own API; the proxy and Databricks serving take a bearer token.
func claudeWiring(r route.Resolved, a Access) wiring {
	w := wiring{flags: []string{"--model", string(r.Model)}}
	if r.ViaProxy || r.Provider != route.ProviderAnthropic {
		w.vars = append([]envVar{{"ANTHROPIC_BASE_URL", a.BaseURL}, {"ANTHROPIC_AUTH_TOKEN", a.Token}}, databricksAliases(r)...)
		w.unset = []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"}
		return w
	}
	w.vars = []envVar{{"ANTHROPIC_BASE_URL", a.BaseURL}, {"ANTHROPIC_API_KEY", a.Token}}
	w.unset = []string{"ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}
	return w
}

// databricksAliases pins haiku/sonnet/opus to Databricks ids and drops betas it rejects; fable widens to Anthropic.
func databricksAliases(r route.Resolved) []envVar {
	if r.Provider != route.ProviderDatabricks {
		return nil
	}
	vars := []envVar{{"CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS", "1"}}
	for _, alias := range []string{"haiku", "sonnet", "opus"} {
		vars = append(vars, envVar{"ANTHROPIC_DEFAULT_" + strings.ToUpper(alias) + "_MODEL", "databricks-claude-" + alias + "-5-5"})
	}
	return vars
}

// openAIBase adds the /v1 the proxy serves OpenAI-shaped wires under; a direct base URL is used as the registry has it.
func openAIBase(r route.Resolved, a Access) string {
	if r.ViaProxy {
		return strings.TrimRight(a.BaseURL, "/") + "/v1"
	}
	return a.BaseURL
}

func ownLoginFlags(agent route.AgentID, model string) []string {
	if model == "" {
		return nil
	}
	if agent == route.AgentCodex {
		return []string{"-m", model}
	}
	return []string{"--model", model}
}

// codexFlags define one model provider by -c overrides, so codex's config.toml is never written.
func codexFlags(base, model string) []string {
	key := "model_providers." + proxyProvider
	return []string{
		"-c", "model_provider=" + strconv.Quote(proxyProvider),
		"-c", key + ".name=" + strconv.Quote(proxyProvider),
		"-c", key + ".base_url=" + strconv.Quote(base),
		"-c", key + ".wire_api=" + strconv.Quote("responses"),
		"-c", key + ".env_key=" + strconv.Quote("OPENAI_API_KEY"),
		"-m", model,
	}
}

// opencodeConfig is the inline config naming one OpenAI-compatible provider whose key opencode reads from env.
func opencodeConfig(base, model string) (string, error) {
	doc := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"model":   proxyProvider + "/" + model,
		"provider": map[string]any{proxyProvider: map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"name":    proxyProvider,
			"options": map[string]any{"baseURL": base, "apiKey": "{env:OPENCODE_API_KEY}"},
			"models":  map[string]any{model: map[string]any{}},
		}},
	}
	raw, err := json.Marshal(doc)
	return string(raw), err
}
