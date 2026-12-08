package launch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// ProxyProvider is the provider id the codex and opencode configs give the routed endpoint.
const ProxyProvider = "claude-code"

// defaultClaudeModel is the main model an own-login Claude launch gets when no --model is given.
const defaultClaudeModel = "opus"

type envVar struct{ name, value string }

// wiring is what a route adds to a launch: env to set, names to drop, and flags ahead of the passthrough args.
type wiring struct {
	vars  []envVar
	unset []string
	flags []string
}

// routeWiring maps a route onto the agent's own endpoint knobs; an own-login launch only picks the model.
func routeWiring(t Target, a Access, parent []string) (wiring, error) {
	if !t.Routed() {
		// A shell left over from a routed session must not steer an own-login launch onto that route.
		unset := append(slices.Clone(routeEnv[t.Agent]), servingEnv[t.Agent]...)
		w := wiring{flags: ownLoginFlags(t.Agent, t.Model), unset: unset}
		if t.Agent == route.AgentClaude && t.Model == "" && envLookup(parent, "ANTHROPIC_MODEL") == "" {
			w.vars = []envVar{{"ANTHROPIC_MODEL", defaultClaudeModel}} // a caller's own ANTHROPIC_MODEL is kept
		}
		if t.Agent == route.AgentOpencode {
			return appendOpencodeTheme(w, parent)
		}
		return w, nil
	}
	r := t.Route
	model := string(r.Model)
	switch t.Agent {
	case route.AgentClaude:
		return claudeWiring(r, a), nil
	case route.AgentCodex:
		return wiring{vars: []envVar{{"OPENAI_API_KEY", a.Token}}, flags: codexFlags(AgentEndpoint(r, a), model)}, nil
	case route.AgentCopilot:
		return wiring{vars: []envVar{
			{"COPILOT_PROVIDER_BASE_URL", AgentEndpoint(r, a)}, {"COPILOT_PROVIDER_TYPE", "openai"},
			{"COPILOT_PROVIDER_WIRE_API", "completions"}, {"COPILOT_MODEL", model},
			{"COPILOT_PROVIDER_BEARER_TOKEN", a.Token},
		}}, nil
	case route.AgentGemini:
		return wiring{vars: []envVar{
			{"AGY_LLM_GATEWAY_URL", strings.TrimRight(a.BaseURL, "/")}, {"AGY_LLM_GATEWAY_WIRE_PROTOCOL", agyWireProtocol(r.Wire)},
			{"AGY_LLM_GATEWAY_MODELS", model}, {"AGY_LLM_GATEWAY_API_KEY", a.Token},
		}, flags: []string{"--model", model}}, nil
	case route.AgentOpencode:
		cfg, err := opencodeConfig(AgentEndpoint(r, a), model)
		if err != nil {
			return wiring{}, err
		}
		w := wiring{vars: []envVar{{"OPENCODE_CONFIG_CONTENT", cfg}, {"OPENCODE_API_KEY", a.Token}}}
		return appendOpencodeTheme(w, parent)
	}
	return wiring{}, fmt.Errorf("launch: unknown agent %q", t.Agent)
}

// routeEnv are the endpoint and credential names a routed launch sets for each agent.
var routeEnv = map[route.AgentID][]string{
	route.AgentClaude: {"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"},
	route.AgentCodex:  {"OPENAI_API_KEY"},
	route.AgentCopilot: {"COPILOT_PROVIDER_BASE_URL", "COPILOT_PROVIDER_TYPE", "COPILOT_PROVIDER_WIRE_API",
		"COPILOT_MODEL", "COPILOT_PROVIDER_BEARER_TOKEN"},
	route.AgentGemini: {"AGY_LLM_GATEWAY_URL", "AGY_LLM_GATEWAY_WIRE_PROTOCOL", "AGY_LLM_GATEWAY_MODELS",
		"AGY_LLM_GATEWAY_API_KEY"},
	route.AgentOpencode: {"OPENCODE_CONFIG_CONTENT", "OPENCODE_API_KEY"},
}

// servingEnv are the names only a Databricks launch sets; any other launch drops what a parent session left.
var servingEnv = map[route.AgentID][]string{
	route.AgentClaude: {"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL", "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"},
}

// claudeWiring sends x-api-key only to Anthropic's own API; the proxy and Databricks serving take a bearer token.
func claudeWiring(r route.Resolved, a Access) wiring {
	base := strings.TrimRight(a.BaseURL, "/")
	w := wiring{flags: []string{"--model", string(r.Model)}}
	if r.Provider != route.ProviderDatabricks {
		w.unset = slices.Clone(servingEnv[route.AgentClaude])
	}
	switch {
	case r.ViaProxy || r.Provider != route.ProviderAnthropic:
		w.vars = append([]envVar{{"ANTHROPIC_BASE_URL", base}, {"ANTHROPIC_AUTH_TOKEN", a.Token}}, databricksAliases(r)...)
		w.unset = append(w.unset, "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN")
	case a.SignIn:
		// The CLI's own sign-in: its stored headless token when there is one, else the login it already holds.
		w.unset = append(w.unset, routeEnv[route.AgentClaude]...)
		if a.Token != "" {
			w.vars = []envVar{{"CLAUDE_CODE_OAUTH_TOKEN", a.Token}}
		}
	default:
		w.vars = []envVar{{"ANTHROPIC_BASE_URL", base}, {"ANTHROPIC_API_KEY", a.Token}}
		w.unset = append(w.unset, "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN")
	}
	return w
}

// databricksAliases pins haiku/sonnet/opus to Databricks ids and drops betas it rejects; fable widens to Anthropic.
func databricksAliases(r route.Resolved) []envVar {
	if r.Provider != route.ProviderDatabricks {
		return nil
	}
	vars := []envVar{{"CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS", "1"}}
	prefix := "databricks-" // a direct launch names the served id; through the proxy, catalog ids map at send
	if r.ViaProxy {
		prefix = ""
	}
	for _, alias := range []string{"haiku", "sonnet", "opus"} {
		vars = append(vars, envVar{"ANTHROPIC_DEFAULT_" + strings.ToUpper(alias) + "_MODEL", prefix + "claude-" + alias + "-5-5"})
	}
	return vars
}

// AgentEndpoint is the base a vendor CLI or runner dials; the proxy serves OpenAI-shaped wires under /v1.
func AgentEndpoint(r route.Resolved, a Access) string {
	// pi dials by wire; the vendor CLIs codex, copilot and opencode always speak OpenAI shapes to the proxy.
	vendorOpenAI := r.Runner != route.RunnerPi &&
		(r.Agent == route.AgentCodex || r.Agent == route.AgentCopilot || r.Agent == route.AgentOpencode)
	openAIShaped := r.Wire == route.WireOpenAI || r.Wire == route.WireResponses || vendorOpenAI
	base := strings.TrimRight(a.BaseURL, "/")
	if openAIShaped {
		keep := ""
		if r.ViaProxy {
			keep = "/p/" + string(r.Profile) // a profile may be named like a leaf (responses)
		}
		base = stripOpenAILeaf(base, keep)
	}
	if r.ViaProxy && openAIShaped {
		if !strings.HasSuffix(base, "/v1") {
			return base + "/v1"
		}
		return base
	}
	return base
}

// stripOpenAILeaf drops trailing /responses or /chat/completions segments that vendor clients append themselves.
func stripOpenAILeaf(base, keep string) string {
	for {
		switch {
		case keep != "" && strings.HasSuffix(base, keep):
			return base
		case strings.HasSuffix(base, "/responses"):
			base = strings.TrimSuffix(base, "/responses")
		case strings.HasSuffix(base, "/chat/completions"):
			base = strings.TrimSuffix(base, "/chat/completions")
		default:
			return base
		}
	}
}

// agyWireProtocol maps a canonical wire to agy's gateway protocol token ("genai" or "openai").
func agyWireProtocol(w route.Wire) string {
	if w == route.WireOpenAI || w == route.WireResponses {
		return "openai"
	}
	return "genai"
}

// codexTrustHooks runs codex's enabled hooks without its per-hook review: the harness writes them (agents sync).
const codexTrustHooks = "--dangerously-bypass-hook-trust"

func ownLoginFlags(agent route.AgentID, model string) []string {
	if agent == route.AgentCodex {
		if model == "" {
			return []string{codexTrustHooks}
		}
		return []string{codexTrustHooks, "-m", model}
	}
	if model == "" {
		return nil
	}
	return []string{"--model", model}
}

// codexFlags define one model provider by -c overrides, so codex's config.toml is never written.
func codexFlags(base, model string) []string {
	base = stripOpenAILeaf(strings.TrimRight(base, "/"), "") // AgentEndpoint already kept a proxy profile tag
	key := "model_providers." + ProxyProvider
	return []string{
		codexTrustHooks,
		"-c", "model_provider=" + strconv.Quote(ProxyProvider),
		"-c", key + ".name=" + strconv.Quote(ProxyProvider),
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
		"model":   ProxyProvider + "/" + model,
		"provider": map[string]any{ProxyProvider: map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"name":    ProxyProvider,
			"options": map[string]any{"baseURL": base, "apiKey": "{env:OPENCODE_API_KEY}"},
			"models":  map[string]any{model: map[string]any{}},
		}},
	}
	raw, err := json.Marshal(doc)
	return string(raw), err
}

// appendOpencodeTheme sets OPENCODE_CLI_CONFIG_CONTENT only when env and cli.json omit a theme, so /theme works.
func appendOpencodeTheme(w wiring, parent []string) (wiring, error) {
	if envLookup(parent, "OPENCODE_CLI_CONFIG_CONTENT") != "" || opencodeHasCLITheme(parent) {
		return w, nil
	}
	cfg, err := opencodeCLIConfig()
	if err != nil || cfg == "" {
		return w, err
	}
	w.vars = append(w.vars, envVar{"OPENCODE_CLI_CONFIG_CONTENT", cfg})
	return w, nil
}

// opencodeCLIConfig wraps theme/opencode.json's theme under OpenCode v2's CLI config schema.
func opencodeCLIConfig() (string, error) {
	path := filepath.Join(paths.ConfigDir(), "theme", "opencode.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("launch: read OpenCode theme source %q: %w", path, err)
	}
	var src map[string]any
	if err := json.Unmarshal(raw, &src); err != nil {
		return "", fmt.Errorf("launch: decode OpenCode theme source %q: %w", path, err)
	}
	theme, ok := src["theme"]
	if !ok || !hasThemeValue(theme) {
		return "", nil
	}
	out, err := json.Marshal(map[string]any{"$schema": "https://opencode.ai/v2/cli.json", "theme": theme})
	return string(out), err
}

// opencodeHasCLITheme reports whether OpenCode's cli.json already configures a theme.
func opencodeHasCLITheme(parent []string) bool {
	raw, err := os.ReadFile(filepath.Join(opencodeConfigDir(parent), "cli.json"))
	if err != nil {
		return false
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	return hasThemeValue(doc["theme"])
}

func hasThemeValue(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t) != ""
	case map[string]any:
		name, _ := t["name"].(string)
		return strings.TrimSpace(name) != ""
	}
	return false
}

func opencodeConfigDir(parent []string) string {
	if dir := envLookup(parent, "OPENCODE_CONFIG_DIR"); dir != "" {
		return dir
	}
	if base := envLookup(parent, "XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "opencode")
	}
	return paths.OpencodeConfigDir()
}

func envLookup(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, prefix); ok {
			val = after
		}
	}
	return val
}
