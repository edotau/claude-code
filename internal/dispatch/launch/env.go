package launch

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// ProxyProvider is the provider id the codex and opencode configs give the routed endpoint.
const ProxyProvider = "claude-code"

// DispatchTokenEnv carries a hop's proxy token or credential to pi and opencode: a name neither vendor interprets
// (OPENCODE_API_KEY would switch on opencode's own hosted provider with the harness token).
const DispatchTokenEnv = "CLAUDE_CODE_DISPATCH_TOKEN"

// DefaultClaudeModel is the main model an interactive Claude launch gets on any provider when no --model is given.
const DefaultClaudeModel = "opus"

// DefaultDatabricksGeminiModel is the default model for Antigravity/Gemini on Databricks without --model.
const DefaultDatabricksGeminiModel = "gemini-4-argon"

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
		var flags []string
		if t.GUI == "" {
			flags = ownLoginFlags(t.Agent, t.Model, t.Effort)
		}
		w := wiring{flags: flags, unset: unset}
		if t.Agent == route.AgentClaude && t.Model == "" && envLookup(parent, "ANTHROPIC_MODEL") == "" {
			w.vars = []envVar{{"ANTHROPIC_MODEL", DefaultClaudeModel}} // a caller's own ANTHROPIC_MODEL is kept
		}
		switch t.Agent {
		case route.AgentCopilot:
			w = copilotLaunch(w, t)
		case route.AgentCodex:
			w = codexLaunch(w, t)
		}
		return applySessionOverlay(w, t, parent, false)
	}
	r := t.Route
	var w wiring
	switch t.Agent {
	case route.AgentClaude:
		w = claudeWiring(r, a, t.GUI != "")
	case route.AgentCodex:
		w = codexLaunch(codexWiring(r, a, t.GUI != ""), t)
	case route.AgentCopilot:
		w = copilotLaunch(copilotWiring(r, a), t)
	case route.AgentGemini:
		w = geminiWiring(r, a, t.Models, t.GUI != "")
	case route.AgentOpencode:
		var err error
		if w, err = opencodeWiring(r, a, t); err != nil {
			return wiring{}, err
		}
	default:
		return wiring{}, fmt.Errorf("launch: unknown agent %q", t.Agent)
	}
	var err error
	if w, err = applySessionOverlay(w, t, parent, true); err != nil {
		return wiring{}, err
	}
	return applyBindingWiring(w, r, t.GUI != ""), nil
}

func applySessionOverlay(w wiring, t Target, parent []string, routed bool) (wiring, error) {
	switch t.Agent {
	case route.AgentClaude:
		if t.GUI == "" {
			w.flags = dropPassedFlags(w.flags, t.Args, "--model", "--effort")
		}
		w.unset = append(w.unset, heldIDEEnv(parent)...)
	case route.AgentGemini:
		if t.GUI == "" {
			w.flags = dropPassedFlags(w.flags, t.Args, "--model", "--effort")
			w.flags = appendAgySettingsFlag(w.flags, t.VendorSettings, t.Args)
		}
	case route.AgentCodex:
		if t.GUI == "" {
			w.flags = append(w.flags, codexOverlayFlags(t, parent)...)
		}
	case route.AgentCopilot:
		w.flags = append(w.flags, t.CopilotFlags...)
	case route.AgentOpencode:
		return applyOpencodeOverlay(w, t, parent, routed)
	}
	return w, nil
}

// heldIDEEnv drops the inherited IDE port when a parent Claude session already holds that IDE connection.
func heldIDEEnv(parent []string) []string {
	if envLookup(parent, "CLAUDE_CODE_SESSION_ID") == "" || envLookup(parent, "CLAUDE_CODE_SSE_PORT") == "" {
		return nil
	}
	return []string{"CLAUDE_CODE_SSE_PORT"}
}

func codexOverlayFlags(t Target, parent []string) []string {
	flags := slices.Clone(t.CodexFlags)
	if hasCodexScanGateFlag(flags) {
		return flags
	}
	gate := effectiveCodexScanGate(t, parent)
	if gate != "" {
		flags = append(flags, "-c", "shell_environment_policy.set.SCAN_GATE="+strconv.Quote(gate))
	}
	return flags
}

func hasCodexScanGateFlag(flags []string) bool {
	for _, f := range flags {
		if strings.HasPrefix(f, "shell_environment_policy.set.SCAN_GATE=") {
			return true
		}
	}
	return false
}

func effectiveCodexScanGate(t Target, parent []string) string {
	if t.ScanGate != "" {
		return string(t.ScanGate)
	}
	for _, src := range [][]string{parent, t.HarnessEnv} {
		if v := envLookup(src, "SCAN_GATE"); v != "" {
			return v
		}
		if v := envLookup(src, "CLAUDE_CODE_SCAN_GATE"); v != "" {
			return v
		}
	}
	return ""
}

func applyOpencodeOverlay(w wiring, t Target, parent []string, routed bool) (wiring, error) {
	if !routed && strings.TrimSpace(t.OpencodePermissions) != "" && envLookup(parent, "OPENCODE_CONFIG_CONTENT") == "" {
		raw := `{"$schema":"https://opencode.ai/config.json","permissions":` + t.OpencodePermissions + `}`
		w.vars = append(w.vars, envVar{"OPENCODE_CONFIG_CONTENT", raw})
	}
	if t.OpencodeAuto || hasFlag(t.Args, "--auto") {
		w.vars = append(w.vars, envVar{"OPENCODE_AUTO_APPROVE", "1"})
		if t.OpencodeAuto && !hasFlag(t.Args, "--auto") {
			w.flags = append(w.flags, "--auto")
		}
	}
	// Only keys cli.json leaves unset arrive here: inline CLI settings override the file while the variable is set.
	if strings.TrimSpace(t.VendorSettings) != "" && envLookup(parent, "OPENCODE_CLI_CONFIG_CONTENT") == "" {
		w.vars = append(w.vars, envVar{"OPENCODE_CLI_CONFIG_CONTENT", t.VendorSettings})
	}
	return w, nil
}

// routeEnv are the endpoint and credential names a routed launch sets for each agent.
var routeEnv = map[route.AgentID][]string{
	route.AgentClaude: {"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"},
	route.AgentCodex:  {"OPENAI_API_KEY"},
	route.AgentCopilot: {"COPILOT_PROVIDER_BASE_URL", "COPILOT_PROVIDER_TYPE", "COPILOT_PROVIDER_WIRE_API",
		"COPILOT_MODEL", "COPILOT_PROVIDER_BEARER_TOKEN", "COPILOT_PROVIDERS_CONFIG", "COPILOT_PROVIDER_API_KEY",
		"COPILOT_PROVIDER_MODEL_ID", "COPILOT_PROVIDER_WIRE_MODEL", "COPILOT_PROVIDER_API_KEY_COMMAND",
		"COPILOT_PROVIDER_HEADERS", "COPILOT_PROVIDER_TRANSPORT", "COPILOT_PROVIDER_AZURE_API_VERSION",
		"COPILOT_PROVIDER_MAX_PROMPT_TOKENS", "COPILOT_PROVIDER_MAX_OUTPUT_TOKENS", "COPILOT_PROVIDER_VISION"},
	route.AgentGemini: {"AGY_LLM_GATEWAY_URL", "AGY_LLM_GATEWAY_WIRE_PROTOCOL", "AGY_LLM_GATEWAY_MODELS",
		"AGY_LLM_GATEWAY_API_KEY"},
	route.AgentOpencode: {"OPENCODE_CONFIG_CONTENT", DispatchTokenEnv},
}

// servingEnv are the names only a Databricks launch sets; any other launch drops what a parent session left.
var servingEnv = map[route.AgentID][]string{
	route.AgentClaude: {"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
		"ANTHROPIC_DEFAULT_OPUS_MODEL", "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"},
}

// AgyGatewayModel maps a Databricks or catalog Gemini model id to Google's canonical name for Antigravity gateway mode.
func AgyGatewayModel(id string) string {
	return vendorcfg.AgyGatewayModel(id)
}

// agyHighModels are canonical Gemini ids where Antigravity recognizes "<id>-high" as the (High) effort tier.
var agyHighModels = map[string]bool{
	"gemini-4-carbon":   true,
	"gemini-4-argon":    true,
	"gemini-4-hydrogen": true,
	"gemini-3.8-flash":  true,
	"gemini-3.7-flash":  true,
	"gemini-3.6-flash":  true,
}

// AgyGatewayModelForEffort appends -high when effort asks for high/xhigh and Antigravity recognizes that tier.
func AgyGatewayModelForEffort(id string, effort route.Effort) string {
	canon := AgyGatewayModel(id)
	if (effort == route.EffortHigh || effort == route.EffortXHigh) && agyHighModels[canon] {
		return canon + "-high"
	}
	return canon
}

// geminiWiring uses agy's native sign-in (unsetting gateway vars) when cli auth carries no API key.
func geminiWiring(r route.Resolved, a Access, models []string, gui bool) wiring {
	model := string(r.Model)
	if !r.ViaProxy && a.SignIn && a.Token == "" {
		var flags []string
		if !gui {
			native := agyNativeModel(model)
			flags = []string{"--model", native}
			if effort := agyEffort(r.Effort); effort != "" && agySupportsEffort(native) {
				flags = append(flags, "--effort", effort)
			}
		}
		return wiring{unset: slices.Clone(routeEnv[route.AgentGemini]), flags: flags}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	proto := agyWireProtocol(r.Wire)
	if !r.ViaProxy && proto == "genai" {
		// agy appends /v1beta itself when AGY_LLM_GATEWAY_WIRE_PROTOCOL=genai.
		base = strings.TrimSuffix(base, "/v1beta")
		base = strings.TrimSuffix(base, "/v1")
	}
	agyModel := AgyGatewayModelForEffort(model, r.Effort)
	var flags []string
	if !gui {
		flags = []string{"--model", agyModel}
		if effort := agyEffort(r.Effort); effort != "" && agySupportsEffort(agyModel) {
			flags = append(flags, "--effort", effort)
		}
	}
	var unset []string
	if r.ViaProxy {
		unset = []string{"AGY_LLM_GATEWAY_CA_CERT", "AGY_LLM_GATEWAY_HEADERS"}
	}
	return wiring{vars: []envVar{
		{"AGY_LLM_GATEWAY_URL", base},
		{"AGY_LLM_GATEWAY_WIRE_PROTOCOL", proto},
		{"AGY_LLM_GATEWAY_MODELS", agyModelList(model, r.Effort, models)},
		{"AGY_LLM_GATEWAY_API_KEY", a.Token},
	}, unset: unset, flags: flags}
}

// agyModelList puts the active launch model+effort first, then (High) tiers of verified models, then (Medium) bases.
func agyModelList(launchModel string, effort route.Effort, models []string) string {
	ids := []string{AgyGatewayModelForEffort(launchModel, effort)}
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	all := append([]string{launchModel}, models...)
	for _, raw := range all {
		if raw == "" || strings.Contains(raw, "-image") {
			continue
		}
		canon := AgyGatewayModel(raw)
		if agyHighModels[canon] {
			add(canon + "-high")
		} else {
			add(canon)
		}
	}
	for _, raw := range all {
		if raw == "" || strings.Contains(raw, "-image") {
			continue
		}
		if canon := AgyGatewayModel(raw); agyHighModels[canon] {
			add(canon)
		}
	}
	return strings.Join(ids, ",")
}

// codexWiring keeps Codex's native ChatGPT login when cli auth has no token; otherwise routes via model_provider.
func codexWiring(r route.Resolved, a Access, gui bool) wiring {
	model := string(r.Model)
	if !r.ViaProxy {
		model = r.DisplayModel()
	}
	if !r.ViaProxy && a.SignIn && a.Token == "" {
		if gui {
			return wiring{unset: slices.Clone(routeEnv[route.AgentCodex])}
		}
		flags := []string{codexTrustHooks, "-m", model}
		if r.Effort != "" {
			flags = append(flags, "-c", "model_reasoning_effort="+strconv.Quote(codexEffort(r.Effort)))
		}
		return wiring{unset: slices.Clone(routeEnv[route.AgentCodex]), flags: flags}
	}
	if gui {
		return wiring{vars: []envVar{{"OPENAI_API_KEY", a.Token}}}
	}
	return wiring{
		vars:  []envVar{{"OPENAI_API_KEY", a.Token}},
		flags: codexFlags(AgentEndpoint(r, a), model, r.Effort),
	}
}

// copilotWiring runs native GitHub sign-in directly when !ViaProxy && SignIn; otherwise sets BYOK/proxy env.
func copilotWiring(r route.Resolved, a Access) wiring {
	model := string(r.Model)
	if !r.ViaProxy && a.SignIn {
		// Copilot's own catalog lists dotted ids; it answers a dashed one with "Model ... is not available".
		w := wiring{unset: slices.Clone(routeEnv[route.AgentCopilot]), flags: []string{"--model", r.DisplayModel()}}
		if a.Token != "" {
			w.vars = []envVar{{"COPILOT_GITHUB_TOKEN", a.Token}}
		}
		if r.Effort != "" {
			w.flags = append(w.flags, "--reasoning-effort", string(r.Effort))
		}
		return w
	}
	typ, api, base := copilotProvider(r, a)
	w := wiring{vars: []envVar{
		{"COPILOT_PROVIDER_BASE_URL", base}, {"COPILOT_PROVIDER_TYPE", typ}, {"COPILOT_MODEL", model},
		{"COPILOT_PROVIDER_MODEL_ID", copilotModelID(model)}, {"COPILOT_PROVIDER_WIRE_MODEL", model},
		{"COPILOT_PROVIDER_BEARER_TOKEN", a.Token},
	}}
	if api != "" {
		w.vars = append(w.vars, envVar{"COPILOT_PROVIDER_WIRE_API", api})
	}
	w.vars = append(w.vars, copilotLimits(model)...)
	for _, name := range routeEnv[route.AgentCopilot] {
		if !slices.ContainsFunc(w.vars, func(v envVar) bool { return v.name == name }) {
			w.unset = append(w.unset, name) // a parent shell's provider knobs must not ride a routed launch
		}
	}
	if r.Effort != "" {
		w.flags = append(w.flags, "--reasoning-effort", string(r.Effort))
	}
	return w
}

// copilotProvider picks Copilot's BYOK type, wire API and base URL from the route's own wire: Claude speaks anthropic.
func copilotProvider(r route.Resolved, a Access) (typ, api, base string) {
	switch r.Wire {
	case route.WireAnthropic:
		return "anthropic", "", strings.TrimRight(a.BaseURL, "/")
	case route.WireResponses:
		return "openai", "responses", AgentEndpoint(r, a)
	}
	return "openai", "completions", AgentEndpoint(r, a)
}

// copilotLimits sizes Copilot's prompt and output from the catalog, so it compacts at the model's real window.
func copilotLimits(model string) []envVar {
	var out []envVar
	if n := models.DefaultContextWindow(model); n > 0 {
		out = append(out, envVar{"COPILOT_PROVIDER_MAX_PROMPT_TOKENS", strconv.Itoa(n)})
	}
	if n := models.DefaultMaxOutput(model); n > 0 {
		out = append(out, envVar{"COPILOT_PROVIDER_MAX_OUTPUT_TOKENS", strconv.Itoa(n)})
	}
	return out
}

// copilotModelID is the well-known (dotted) id Copilot keys model limits and prompting on.
func copilotModelID(model string) string {
	return string(route.ModelNamingSpec{VersionSeparator: "."}.FormatServed(route.ModelID(model)))
}

// copilotLaunch pins COPILOT_HOME on every copilot launch and drops wiring flags the caller passes itself.
func copilotLaunch(w wiring, t Target) wiring {
	w.vars = append(w.vars, envVar{"COPILOT_HOME", paths.CopilotHome()})
	w.flags = dropPassedFlags(w.flags, t.Args, "--model", "--reasoning-effort")
	return w
}

// codexLaunch drops the wiring's -m when the caller names a model (codex refuses the flag twice) and opens the
// tool-shell environment to the harness env: codex's "core" policy passes spawned commands a trimmed set.
func codexLaunch(w wiring, t Target) wiring {
	if t.GUI != "" {
		return w
	}
	args := t.Args
	if hasFlag(args, "--model") {
		args = append(slices.Clone(args), "-m")
	}
	w.flags = dropPassedFlags(w.flags, args, "-m")
	if slices.ContainsFunc(t.Args, codexSetsReasoningEffort) {
		w.flags = dropCodexConfigKey(w.flags, "model_reasoning_effort=")
	}
	if len(t.HarnessEnv) == 0 || slices.ContainsFunc(t.Args, codexSetsShellEnv) {
		return w
	}
	w.flags = append(w.flags, "-c", `shell_environment_policy.inherit="all"`)
	for _, name := range routeEnv[route.AgentCodex] {
		// Names only: the route credential stays in codex's own process and out of the commands it runs.
		w.flags = append(w.flags, "-c", "shell_environment_policy.filters."+name+`="exclude"`)
	}
	return w
}

func codexSetsShellEnv(arg string) bool {
	return strings.HasPrefix(arg, "shell_environment_policy.inherit=")
}

func codexSetsReasoningEffort(arg string) bool {
	return strings.HasPrefix(arg, "model_reasoning_effort=")
}

func dropCodexConfigKey(flags []string, prefix string) []string {
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		if flags[i] == "-c" && i+1 < len(flags) && strings.HasPrefix(flags[i+1], prefix) {
			i++
			continue
		}
		out = append(out, flags[i])
	}
	return out
}

// dropPassedFlags removes each "name value" pair from flags when args already carries that flag.
func dropPassedFlags(flags, args []string, names ...string) []string {
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		if slices.Contains(names, flags[i]) && hasFlag(args, flags[i]) {
			i++
			continue
		}
		out = append(out, flags[i])
	}
	return out
}

// claudeWiring chooses auth transport from the row mechanism (proxy, sign-in, x-api-key, or bearer), never provider ID.
func claudeWiring(r route.Resolved, a Access, gui bool) wiring {
	base := strings.TrimRight(a.BaseURL, "/")
	var w wiring
	if gui {
		w.vars = append(w.vars, envVar{"ANTHROPIC_MODEL", r.CLIArg()})
		if effort := claudeEffort(r.Effort); effort != "" {
			w.vars = append(w.vars, envVar{"CLAUDE_CODE_EFFORT_LEVEL", effort})
		}
	} else {
		// The full served id on every route, so Claude's status line, /model and transcript show the provider prefix.
		w = wiring{flags: []string{"--model", r.CLIArg()}, unset: []string{"ANTHROPIC_MODEL"}}
		if effort := claudeEffort(r.Effort); effort != "" {
			w.flags = append(w.flags, "--effort", effort)
		}
	}
	if r.Binding == nil && r.Surface != route.SurfaceServing && r.Surface != route.SurfaceGateway &&
		r.NamingInfo().Prefix() == "" {
		w.unset = append(w.unset, servingEnv[route.AgentClaude]...)
	}
	apiKeyHeader := strings.EqualFold(r.AuthInfo().Header, "x-api-key") ||
		(r.AuthInfo().Header == "" && r.Surface == route.SurfaceDirect && r.Wire == route.WireAnthropic)
	switch {
	case r.ViaProxy:
		w.vars = append(w.vars, envVar{"ANTHROPIC_BASE_URL", base}, envVar{"ANTHROPIC_AUTH_TOKEN", a.Token})
		w.unset = append(w.unset, "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_ENTRYPOINT")
	case a.SignIn:
		// The CLI's own sign-in: its stored headless token when there is one, else the login it already holds.
		w.unset = append(w.unset, routeEnv[route.AgentClaude]...)
		if a.Token != "" {
			w.vars = append(w.vars, envVar{"CLAUDE_CODE_OAUTH_TOKEN", a.Token})
		} else {
			w.unset = append(w.unset, "CLAUDE_CODE_OAUTH_TOKEN")
		}
	case apiKeyHeader:
		w.vars = append(w.vars, envVar{"ANTHROPIC_BASE_URL", base}, envVar{"ANTHROPIC_API_KEY", a.Token})
		w.unset = append(w.unset, "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_ENTRYPOINT")
	default:
		w.vars = append(w.vars, envVar{"ANTHROPIC_BASE_URL", base}, envVar{"ANTHROPIC_AUTH_TOKEN", a.Token})
		w.unset = append(w.unset, "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_ENTRYPOINT")
	}
	return w
}

// applyBindingWiring overlays row-declared env_set, env_unset, and cli_flags onto w.
func applyBindingWiring(w wiring, r route.Resolved, gui bool) wiring {
	b := r.AgentBinding()
	if b.IsZero() {
		return w
	}
	// Proxied or not, Claude gets full served ids (the proxy accepts them), so /model aliases show the prefix too.
	servedPrefix := r.NamingInfo().Prefix()
	if r.Provider.IsDatabricksWorkspace() && (r.Provider == route.ProviderAIGateway || r.Surface == route.SurfaceGateway) &&
		(servedPrefix == "" || servedPrefix == "databricks-") {
		servedPrefix = "system.ai."
	}
	for _, k := range slices.Sorted(maps.Keys(b.EnvSet)) {
		val := strings.ReplaceAll(b.EnvSet[k], "{served_prefix}", servedPrefix)
		val = strings.ReplaceAll(val, "{model}", string(r.Model))
		val = expandWindow(expandAliases(val))
		w.vars = append(w.vars, envVar{k, val})
	}
	w.unset = append(w.unset, b.EnvUnset...)
	if !gui {
		w.flags = append(w.flags, b.CLIFlags...)
	}
	return w
}

// expandAliases replaces {alias:<name>} with the catalog's current id for that alias (models/defaults.json), so a
// binding names "the newest sonnet" instead of a version that goes stale; an unknown alias is left as written.
func expandAliases(val string) string {
	for strings.Contains(val, "{alias:") {
		i := strings.Index(val, "{alias:")
		j := strings.Index(val[i:], "}")
		if j < 0 {
			return val
		}
		name := val[i+len("{alias:") : i+j]
		id, ok := catalogAliases()[name]
		if !ok {
			return val
		}
		val = val[:i] + id + val[i+j+1:]
	}
	return val
}

// expandWindow turns a trailing {1m} into Claude Code's [1m] marker when the model before it has a 1M catalog window.
func expandWindow(val string) string {
	base, ok := strings.CutSuffix(val, "{1m}")
	if !ok {
		return val
	}
	if models.DefaultContextWindow(base) >= 1_000_000 {
		return base + "[1m]"
	}
	return base
}

// catalogAliases reads the embedded model catalog's alias table once.
var catalogAliases = sync.OnceValue(func() map[string]string {
	var doc struct {
		Aliases map[string]string `json:"aliases"`
	}
	_ = json.Unmarshal(assets.ModelDefaults(), &doc)
	return doc.Aliases
})

// AgentEndpoint is the base a vendor CLI or runner dials; the proxy serves OpenAI-shaped wires under /v1.
func AgentEndpoint(r route.Resolved, a Access) string {
	// Tokenless native CLI logins (google·agy, openai·chatgpt) use the vendor CLI's own built-in endpoint.
	if !r.ViaProxy && a.SignIn && a.Token == "" {
		return ""
	}
	// pi dials by wire; codex, opencode and copilot (off the anthropic wire) speak OpenAI shapes to the proxy.
	vendorOpenAI := r.Runner != route.RunnerPi &&
		(r.Agent == route.AgentCodex || r.Agent == route.AgentCopilot || r.Agent == route.AgentOpencode)
	openAIShaped := r.Wire == route.WireOpenAI || r.Wire == route.WireResponses || vendorOpenAI
	base := strings.TrimRight(a.BaseURL, "/")
	if openAIShaped {
		base = stripOpenAILeaf(base, proxyKeepTag(r, base))
	}
	if r.ViaProxy && openAIShaped {
		if !strings.HasSuffix(base, "/v1") {
			return base + "/v1"
		}
		return base
	}
	return base
}

// proxyKeepTag names the trailing proxy path segment (/p/<profile>, /p/<profile>/g, or /g) stripOpenAILeaf must keep.
func proxyKeepTag(r route.Resolved, base string) string {
	if !r.ViaProxy {
		return ""
	}
	profileTag := "/p/" + string(r.Profile)
	if r.Surface == route.SurfaceGateway {
		gwTag := profileTag + "/g"
		if strings.HasSuffix(base, gwTag) || strings.Contains(base, gwTag+"/") {
			return gwTag
		}
		if strings.HasSuffix(base, "/g") || strings.Contains(base, "/g/") {
			return "/g"
		}
	}
	return profileTag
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

func ownLoginFlags(agent route.AgentID, model string, effort route.Effort) []string {
	var flags []string
	switch agent {
	case route.AgentCodex:
		flags = append(flags, codexTrustHooks)
		if model != "" {
			flags = append(flags, "-m", model)
		}
		if effort != "" {
			flags = append(flags, "-c", "model_reasoning_effort="+strconv.Quote(codexEffort(effort)))
		}
	case route.AgentClaude:
		if model != "" {
			flags = append(flags, "--model", model)
		}
		if e := claudeEffort(effort); e != "" {
			flags = append(flags, "--effort", e)
		}
	case route.AgentGemini:
		rendered := agyNativeModel(model)
		if rendered != "" {
			flags = append(flags, "--model", rendered)
		}
		if e := agyEffort(effort); e != "" && agySupportsEffort(rendered) {
			flags = append(flags, "--effort", e)
		}
	case route.AgentCopilot:
		if model != "" {
			flags = append(flags, "--model", copilotModelID(model))
		}
		if effort != "" {
			flags = append(flags, "--reasoning-effort", string(effort))
		}
	case route.AgentOpencode:
		// The root opencode command has no --model, and a plain id names no opencode provider: the TUI picks it.
	default:
		if model != "" {
			flags = append(flags, "--model", model)
		}
	}
	return flags
}

// codexFlags define one model provider by -c overrides, so codex's config.toml is never written.
func codexFlags(base, model string, effort route.Effort) []string {
	base = stripOpenAILeaf(strings.TrimRight(base, "/"), "") // AgentEndpoint already kept a proxy profile tag
	key := "model_providers." + ProxyProvider
	flags := []string{
		codexTrustHooks,
		"-c", "model_provider=" + strconv.Quote(ProxyProvider),
		"-c", key + ".name=" + strconv.Quote(ProxyProvider),
		"-c", key + ".base_url=" + strconv.Quote(base),
		"-c", key + ".wire_api=" + strconv.Quote("responses"),
		"-c", key + ".env_key=" + strconv.Quote("OPENAI_API_KEY"),
		"-m", model,
	}
	if effort != "" {
		flags = append(flags, "-c", "model_reasoning_effort="+strconv.Quote(codexEffort(effort)))
	}
	return flags
}

func opencodeWiring(r route.Resolved, a Access, t Target) (wiring, error) {
	var (
		cfg string
		err error
	)
	if r.ViaProxy {
		cfg, err = opencodeProxyConfig(a.BaseURL, r.Wire, string(r.Model), t.Models, r.Effort, t.OpencodePermissions)
	} else {
		cfg, err = opencodeConfig(AgentEndpoint(r, a), string(r.Model), t.Models, r.Effort, t.OpencodePermissions)
	}
	if err != nil {
		return wiring{}, err
	}
	w := wiring{vars: []envVar{{"OPENCODE_CONFIG_CONTENT", cfg}, {DispatchTokenEnv, a.Token}}}
	if !hasFlag(t.Args, "--standalone") && !hasFlag(t.Args, "--server") {
		// The shared background service owns its own config and env; only a private server sees this route.
		w.flags = append(w.flags, "--standalone")
	}
	return w, nil
}

// opencodeProxyConfig builds a 4-wire native OpenCode v2 config so proxied sessions avoid cross-wire translation.
func opencodeProxyConfig(
	base string, wire route.Wire, model string, models []string, effort route.Effort, permsJSON string,
) (string, error) {
	doc := vendorcfg.OpencodeMultiWireConfig(
		base, DispatchTokenEnv, vendorcfg.OpencodeProviderForWire(wire), model, effort, models,
	)
	if strings.TrimSpace(permsJSON) != "" {
		doc["permissions"] = json.RawMessage(permsJSON)
	}
	raw, err := json.Marshal(doc)
	return string(raw), err
}

// opencodeConfig is the inline config naming a direct custom endpoint; opencode reads its key from DispatchTokenEnv.
func opencodeConfig(base, model string, models []string, effort route.Effort, permsJSON string) (string, error) {
	doc := vendorcfg.OpencodeRouteConfig(vendorcfg.OpencodeRoute{
		Provider: ProxyProvider, Base: base, KeyEnv: DispatchTokenEnv, Model: model, Models: models, Effort: effort,
	})
	if strings.TrimSpace(permsJSON) != "" {
		doc["permissions"] = json.RawMessage(permsJSON)
	}
	raw, err := json.Marshal(doc)
	return string(raw), err
}

// OpencodePoolConfig is the inline config a warm opencode server starts on: all four wire-native proxy providers.
func OpencodePoolConfig(base string, models []string) (string, error) {
	raw, err := json.Marshal(vendorcfg.OpencodeMultiWireConfig(base, DispatchTokenEnv, "", "", "", models))
	return string(raw), err
}

func appendAgySettingsFlag(flags []string, settingsJSON string, passthrough []string) []string {
	if strings.TrimSpace(settingsJSON) == "" || hasFlag(passthrough, "--settings") {
		return flags
	}
	return append(flags, "--settings", settingsJSON)
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}

func agyNativeModel(model string) string {
	switch model {
	case "gemini-4-argon":
		return "Orchestrator (Argon)"
	case "gemini-4-carbon":
		return "Orchestrator (Carbon)"
	case "gemini-4-carbon-high":
		return "Gemini 4 Carbon (High)"
	case "gemini-4-neon":
		return "Orchestrator (Neon)"
	case "gemini-4-hydrogen":
		return "Gemini 4 Hydrogen (High)"
	case "gemini-3-8-flash":
		return "Gemini 4 Carbon (Low)"
	default:
		return model
	}
}

// agySupportsEffort reports false for built-in picker labels that reject --effort (Orchestrator or baked tiers).
func agySupportsEffort(modelFlag string) bool {
	return modelFlag == "" || (!strings.HasPrefix(modelFlag, "Orchestrator (") && !strings.HasSuffix(modelFlag, ")"))
}

func codexEffort(effort route.Effort) string {
	if effort == route.EffortMinimal {
		return string(route.EffortLow)
	}
	return string(effort)
}

func agyEffort(effort route.Effort) string {
	if effort == route.EffortMinimal {
		return string(route.EffortLow)
	}
	return string(effort)
}

func claudeEffort(effort route.Effort) string {
	if effort == route.EffortMinimal {
		return string(route.EffortLow)
	}
	return string(effort)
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
