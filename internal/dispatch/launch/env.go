package launch

import (
	"cmp"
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

// CodexLaunchProvider is the id a codex launch's -c flags define, apart from the table config.toml may hold.
const CodexLaunchProvider = "claude-code-launch"

// DispatchTokenEnv carries a hop's proxy token to pi and opencode under a name neither vendor interprets.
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
		unset := append(slices.Clone(routeEnv[t.Agent]), servingEnv[t.Agent]...)
		var flags []string
		if !t.HostDriven() {
			flags = ownLoginFlags(t.Agent, t.Model, t.Effort)
		}
		w := wiring{flags: flags, unset: unset, vars: ownLoginClaudeModel(t, parent)}
		switch t.Agent {
		case route.AgentCopilot:
			w = copilotLaunch(w, t, parent)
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
		w = copilotLaunch(copilotWiring(r, a, t.HostDriven()), t, parent)
	case route.AgentGemini:
		w = geminiWiring(r, a, t.Models, t.HostDriven())
	case route.AgentOpencode:
		var err error
		if w, err = opencodeWiring(r, a, t, parent); err != nil {
			return wiring{}, err
		}
	case route.AgentQwen:
		w = qwenWiring(r, a)
	default:
		return wiring{}, fmt.Errorf("launch: unknown agent %q", t.Agent)
	}
	if len(w.vars) > 0 {
		w.unset = append(w.unset, routeOverrides[t.Agent]...)
	}
	var err error
	if w, err = applySessionOverlay(w, t, parent, true); err != nil {
		return wiring{}, err
	}
	return offloadAliases(applyBindingWiring(w, r, t.GUI != ""), t.Offload), nil
}

// offloadAliases points the model alias names at the offload route's served ids, over what the launch route set.
func offloadAliases(w wiring, to route.Resolved) wiring {
	vars := bindingVars(to)
	if len(vars) == 0 {
		return w
	}
	named := func(name string) bool {
		return slices.ContainsFunc(vars, func(v envVar) bool { return v.name == name })
	}
	w.vars = slices.DeleteFunc(slices.Clone(w.vars), func(v envVar) bool { return named(v.name) })
	w.unset = slices.DeleteFunc(slices.Clone(w.unset), named)
	w.vars = append(w.vars, vars...)
	return w
}

// ownLoginClaudeModel names an own-login Claude launch's model in env: a GUI launch takes no --model flag.
func ownLoginClaudeModel(t Target, parent []string) []envVar {
	switch {
	case t.Agent != route.AgentClaude:
		return nil
	case t.GUI != "" && t.Model != "":
		return []envVar{{"ANTHROPIC_MODEL", t.Model}}
	case t.Model == "" && envLookup(parent, "ANTHROPIC_MODEL") == "":
		return []envVar{{"ANTHROPIC_MODEL", DefaultClaudeModel}}
	}
	return nil
}

func applySessionOverlay(w wiring, t Target, parent []string, routed bool) (wiring, error) {
	switch t.Agent {
	case route.AgentClaude:
		if t.GUI == "" {
			w.flags = dropPassedFlags(w.flags, t.Args, "--model", "--effort")
		}
		w.unset = append(w.unset, heldIDEEnv(parent)...)
	case route.AgentGemini:
		if !t.HostDriven() {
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
	gate := CodexScanGate(t, parent)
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

// CodexScanGate is the scan gate a Codex launch runs with: the target's own, else the parent's, else the harness env's.
func CodexScanGate(t Target, parent []string) string {
	if t.ScanGate != "" {
		return string(t.ScanGate)
	}
	for _, src := range [][]string{parent, t.HarnessEnv} {
		if v := strings.TrimSpace(envLookup(src, "SCAN_GATE")); v != "" {
			return v
		}
		if v := strings.TrimSpace(envLookup(src, "CLAUDE_CODE_SCAN_GATE")); v != "" {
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
	if t.OpencodeAuto || HasFlag(t.Args, "--auto") {
		w.vars = append(w.vars, envVar{"OPENCODE_AUTO_APPROVE", "1"})
		if t.OpencodeAuto && !t.HostServer && !HasFlag(t.Args, "--auto") {
			w.flags = append(w.flags, "--auto")
		}
	}
	if strings.TrimSpace(t.VendorSettings) != "" && envLookup(parent, "OPENCODE_CLI_CONFIG_CONTENT") == "" {
		w.vars = append(w.vars, envVar{"OPENCODE_CLI_CONFIG_CONTENT", t.VendorSettings})
	}
	return w, nil
}

// routeEnv are the endpoint, credential and window names a routed launch sets for each agent.
var routeEnv = map[route.AgentID][]string{
	route.AgentClaude: {"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY",
		"CLAUDE_CODE_MAX_CONTEXT_TOKENS"},
	route.AgentCodex: {"OPENAI_API_KEY"},
	route.AgentCopilot: {"COPILOT_PROVIDER_BASE_URL", "COPILOT_PROVIDER_TYPE", "COPILOT_PROVIDER_WIRE_API",
		"COPILOT_MODEL", "COPILOT_PROVIDER_BEARER_TOKEN", "COPILOT_PROVIDERS_CONFIG", "COPILOT_PROVIDER_API_KEY",
		"COPILOT_PROVIDER_MODEL_ID", "COPILOT_PROVIDER_WIRE_MODEL", "COPILOT_PROVIDER_API_KEY_COMMAND",
		"COPILOT_PROVIDER_HEADERS", "COPILOT_PROVIDER_TRANSPORT", "COPILOT_PROVIDER_AZURE_API_VERSION",
		"COPILOT_PROVIDER_MAX_PROMPT_TOKENS", "COPILOT_PROVIDER_MAX_OUTPUT_TOKENS", "COPILOT_PROVIDER_VISION"},
	route.AgentGemini: {"AGY_LLM_GATEWAY_URL", "AGY_LLM_GATEWAY_WIRE_PROTOCOL", "AGY_LLM_GATEWAY_MODELS",
		"AGY_LLM_GATEWAY_API_KEY"},
	route.AgentOpencode: {"OPENCODE_CONFIG_CONTENT", DispatchTokenEnv},
	route.AgentQwen:     {"OPENAI_BASE_URL", "OPENAI_API_KEY", "OPENAI_MODEL", "OPENAI_WIRE_API", "QWEN_OAUTH"},
}

// routeOverrides are names a vendor reads ahead of the endpoint a route sets; a wiring that sets one drops them.
var routeOverrides = map[route.AgentID][]string{
	route.AgentGemini: {"GEMINI_API_KEY", "GOOGLE_API_KEY"},
	route.AgentQwen:   {"QWEN_OAUTH", "OPENAI_WIRE_API"},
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
			flags = agyModelFlags(agyNativeModel(model), r.Effort)
		}
		return wiring{unset: slices.Clone(routeEnv[route.AgentGemini]), flags: flags}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	proto := agyWireProtocol(r.Wire)
	if !r.ViaProxy && proto == "genai" {
		base = strings.TrimSuffix(base, "/v1beta")
		base = strings.TrimSuffix(base, "/v1")
	}
	agyModel := AgyGatewayModelForEffort(model, r.Effort)
	var flags []string
	if !gui {
		flags = agyModelFlags(agyModel, r.Effort)
	}
	vars := []envVar{
		{"AGY_LLM_GATEWAY_URL", base},
		{"AGY_LLM_GATEWAY_WIRE_PROTOCOL", proto},
		{"AGY_LLM_GATEWAY_MODELS", agyModelList(model, r.Effort, models)},
		{"AGY_LLM_GATEWAY_API_KEY", a.Token},
	}
	var unset []string
	if r.ViaProxy {
		unset = []string{"AGY_LLM_GATEWAY_CA_CERT", "AGY_LLM_GATEWAY_HEADERS"}
	}
	if r.ViaProxy && gui {
		vars = append(vars, agyPlatformPlaceholders...)
	}
	return wiring{vars: vars, unset: unset, flags: flags}
}

// agyPlatformPlaceholders let a host's agent-platform authenticate pass while the gateway serves every prompt.
var agyPlatformPlaceholders = []envVar{
	{"GOOGLE_CLOUD_PROJECT", "claude-code-gateway"},
	{"GOOGLE_CLOUD_LOCATION", "global"},
}

// agyModelFlags names the model and, when the label allows it, the effort flags of one CLI gemini launch.
func agyModelFlags(model string, effort route.Effort) []string {
	flags := []string{"--model", model}
	if e := effort.VendorFlag(); e != "" && agySupportsEffort(model) {
		flags = append(flags, "--effort", e)
	}
	return flags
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
			flags = append(flags, "-c", "model_reasoning_effort="+strconv.Quote(r.Effort.VendorFlag()))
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
func copilotWiring(r route.Resolved, a Access, hostDriven bool) wiring {
	model := string(r.Model)
	if !r.ViaProxy && a.SignIn {
		w := wiring{unset: slices.Clone(routeEnv[route.AgentCopilot])}
		if a.Token != "" {
			w.vars = []envVar{{"COPILOT_GITHUB_TOKEN", a.Token}}
		}
		if !hostDriven {
			w.flags = []string{"--model", r.DisplayModel()}
			if r.Effort != "" {
				w.flags = append(w.flags, "--reasoning-effort", string(r.Effort))
			}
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
	w.vars = append(w.vars, copilotLimits(r)...)
	for _, name := range routeEnv[route.AgentCopilot] {
		if !slices.ContainsFunc(w.vars, func(v envVar) bool { return v.name == name }) {
			w.unset = append(w.unset, name)
		}
	}
	if !hostDriven && r.Effort != "" {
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
func copilotLimits(r route.Resolved) []envVar {
	var out []envVar
	window, output := routeLimits(r)
	prompt := window
	if r.Wire != route.WireResponses && output < window/2 {
		prompt -= output
	}
	if prompt > 0 {
		out = append(out, envVar{"COPILOT_PROVIDER_MAX_PROMPT_TOKENS", strconv.Itoa(prompt)})
	}
	if output > 0 {
		out = append(out, envVar{"COPILOT_PROVIDER_MAX_OUTPUT_TOKENS", strconv.Itoa(output)})
	}
	return out
}

// routeLimits is the route's own prompt and output limits, else the shipped catalog's for a route stored without them.
func routeLimits(r route.Resolved) (window, output int) {
	model := string(r.Model)
	return cmp.Or(r.ContextWindow, models.DefaultContextWindow(model)), cmp.Or(r.MaxOutput, models.DefaultMaxOutput(model))
}

// copilotModelID is the well-known (dotted) id Copilot keys model limits and prompting on.
func copilotModelID(model string) string {
	return string(route.ModelNamingSpec{VersionSeparator: "."}.FormatServed(route.ModelID(model)))
}

// copilotLaunch pins COPILOT_HOME, the launching env's own first, and drops wiring flags the caller passes itself.
func copilotLaunch(w wiring, t Target, parent []string) wiring {
	home := envLookup(parent, "COPILOT_HOME")
	if home == "" {
		home = paths.CopilotHome()
	}
	w.vars = append(w.vars, envVar{"COPILOT_HOME", home})
	argModel, dropModel, dropEffort := scanCopilotArgs(t.Args)
	if !dropEffort && copilotPicksAuto(w, argModel, dropModel) {
		dropEffort = true
	}
	if dropModel || dropEffort {
		w.flags = dropCopilotFlags(w.flags, dropModel, dropEffort)
	}
	return w
}

func scanCopilotArgs(args []string) (model string, hasModel, hasEffort bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--model" {
			hasModel = true
			if i+1 < len(args) {
				model = args[i+1]
				i++
			}
		} else if v, ok := strings.CutPrefix(a, "--model="); ok {
			hasModel = true
			model = v
		} else if a == "--reasoning-effort" || strings.HasPrefix(a, "--reasoning-effort=") {
			hasEffort = true
		}
	}
	return model, hasModel, hasEffort
}

func copilotPicksAuto(w wiring, argModel string, hasArgModel bool) bool {
	model := argModel
	if !hasArgModel {
		model = "auto"
		for _, v := range w.vars {
			if v.name == "COPILOT_MODEL" {
				model = v.value
			}
		}
		model = lastModelFlag(w.flags, model)
	}
	model = strings.TrimSpace(model)
	return model == "" || strings.EqualFold(model, "auto")
}

func dropCopilotFlags(flags []string, dropModel, dropEffort bool) []string {
	match := func(f string) bool {
		return (dropModel && f == "--model") || (dropEffort && f == "--reasoning-effort")
	}
	for len(flags) >= 2 && match(flags[0]) {
		flags = flags[2:]
	}
	for len(flags) >= 2 && match(flags[len(flags)-2]) {
		flags = flags[: len(flags)-2 : len(flags)-2]
	}
	first := -1
	for i := 0; i < len(flags); i++ {
		if match(flags[i]) {
			first = i
			break
		}
	}
	if first < 0 {
		return flags
	}
	out := make([]string, first, len(flags))
	copy(out, flags[:first])
	for i := first + 2; i < len(flags); i++ {
		if match(flags[i]) {
			i++
			continue
		}
		out = append(out, flags[i])
	}
	return out
}

func lastModelFlag(args []string, cur string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if v, ok := strings.CutPrefix(arg, "--model="); ok {
			cur = v
		} else if arg == "--model" && i+1 < len(args) {
			cur = args[i+1]
			i++
		}
	}
	return cur
}

// codexLaunch drops the wiring's -m when the caller names a model and opens codex's tool-shell env to the harness env.
func codexLaunch(w wiring, t Target) wiring {
	if t.GUI != "" {
		return w
	}
	args := t.Args
	if HasFlag(args, "--model") {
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
	if len(flags) == 0 || len(args) == 0 {
		return flags
	}
	first := -1
	for i := 0; i < len(flags); i++ {
		if slices.Contains(names, flags[i]) && HasFlag(args, flags[i]) {
			first = i
			break
		}
	}
	if first < 0 {
		return flags
	}
	out := make([]string, first, len(flags))
	copy(out, flags[:first])
	for i := first + 2; i < len(flags); i++ {
		if slices.Contains(names, flags[i]) && HasFlag(args, flags[i]) {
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
		if effort := r.Effort.VendorFlag(); effort != "" {
			w.vars = append(w.vars, envVar{"CLAUDE_CODE_EFFORT_LEVEL", effort})
		}
	} else {
		w = wiring{flags: []string{"--model", r.CLIArg()}, unset: []string{"ANTHROPIC_MODEL"}}
		if effort := r.Effort.VendorFlag(); effort != "" {
			w.flags = append(w.flags, "--effort", effort)
		}
	}
	if r.Binding == nil && r.Surface != route.SurfaceServing && r.Surface != route.SurfaceGateway &&
		r.NamingInfo().Prefix() == "" {
		w.unset = append(w.unset, servingEnv[route.AgentClaude]...)
	}
	if window, _ := routeLimits(r); window > 0 && !strings.Contains(strings.ToLower(string(r.Model)), "claude") {
		w.vars = append(w.vars, envVar{"CLAUDE_CODE_MAX_CONTEXT_TOKENS", strconv.Itoa(window)})
	} else {
		w.unset = append(w.unset, "CLAUDE_CODE_MAX_CONTEXT_TOKENS")
	}
	apiKeyHeader := strings.EqualFold(r.AuthInfo().Header, "x-api-key") ||
		(r.AuthInfo().Header == "" && r.Surface == route.SurfaceDirect && r.Wire == route.WireAnthropic)
	switch {
	case r.ViaProxy:
		w.vars = append(w.vars, envVar{"ANTHROPIC_BASE_URL", base}, envVar{"ANTHROPIC_AUTH_TOKEN", a.Token})
		w.unset = append(w.unset, "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_ENTRYPOINT")
	case a.SignIn:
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
	w.vars = append(w.vars, bindingVars(r)...)
	w.unset = append(w.unset, b.EnvUnset...)
	if !gui {
		w.flags = append(w.flags, b.CLIFlags...)
	}
	return w
}

// bindingVars expands the route binding's env_set templates: served prefix, model, catalog aliases and 1M marker.
func bindingVars(r route.Resolved) []envVar {
	b := r.AgentBinding()
	servedPrefix := r.NamingInfo().Prefix()
	if r.Provider.IsDatabricksWorkspace() && (r.Provider == route.ProviderAIGateway || r.Surface == route.SurfaceGateway) &&
		(servedPrefix == "" || servedPrefix == "databricks-") {
		servedPrefix = "system.ai."
	}
	vars := make([]envVar, 0, len(b.EnvSet))
	for _, k := range slices.Sorted(maps.Keys(b.EnvSet)) {
		val := strings.ReplaceAll(b.EnvSet[k], "{served_prefix}", servedPrefix)
		val = strings.ReplaceAll(val, "{model}", string(r.Model))
		vars = append(vars, envVar{k, expandWindow(expandAliases(val))})
	}
	return vars
}

// expandAliases replaces {alias:<name>} with the catalog's current id; an unknown alias is left as written.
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
	if !r.ViaProxy && a.SignIn && a.Token == "" {
		return ""
	}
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
			flags = append(flags, "-c", "model_reasoning_effort="+strconv.Quote(effort.VendorFlag()))
		}
	case route.AgentClaude:
		if model != "" {
			flags = append(flags, "--model", model)
		}
		if e := effort.VendorFlag(); e != "" {
			flags = append(flags, "--effort", e)
		}
	case route.AgentGemini:
		rendered := agyNativeModel(model)
		if rendered != "" {
			flags = append(flags, "--model", rendered)
		}
		if e := effort.VendorFlag(); e != "" && agySupportsEffort(rendered) {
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
	default:
		if model != "" {
			flags = append(flags, "--model", model)
		}
	}
	return flags
}

// codexFlags define their own model provider by -c overrides, so config.toml is neither written nor merged into.
func codexFlags(base, model string, effort route.Effort) []string {
	base = stripOpenAILeaf(strings.TrimRight(base, "/"), "")
	key := "model_providers." + CodexLaunchProvider
	flags := []string{
		codexTrustHooks,
		"-c", "model_provider=" + strconv.Quote(CodexLaunchProvider),
		"-c", key + ".name=" + strconv.Quote(CodexLaunchProvider),
		"-c", key + ".base_url=" + strconv.Quote(base),
		"-c", key + ".wire_api=" + strconv.Quote("responses"),
		"-c", key + ".env_key=" + strconv.Quote("OPENAI_API_KEY"),
		"-m", model,
	}
	if effort != "" {
		flags = append(flags, "-c", "model_reasoning_effort="+strconv.Quote(effort.VendorFlag()))
	}
	return flags
}

func opencodeWiring(r route.Resolved, a Access, t Target, parent []string) (wiring, error) {
	var (
		cfg string
		err error
	)
	switch {
	case t.HostServer && r.ViaProxy:
		cfg, err = hostOpencodeConfig(envLookup(parent, "OPENCODE_CONFIG_CONTENT"), a.BaseURL, t.Models, t.ModelNames)
	case r.ViaProxy:
		cfg, err = opencodeProxyConfig(
			a.BaseURL, r.Wire, string(r.Model), t.Models, t.ModelNames, r.Effort, t.OpencodePermissions,
		)
	default:
		cfg, err = opencodeConfig(AgentEndpoint(r, a), string(r.Model), t.Models, r.Effort, t.OpencodePermissions)
	}
	if err != nil {
		return wiring{}, err
	}
	w := wiring{vars: []envVar{{"OPENCODE_CONFIG_CONTENT", cfg}, {DispatchTokenEnv, a.Token}}}
	if !t.HostServer && !HasFlag(t.Args, "--standalone") && !HasFlag(t.Args, "--server") {
		w.flags = append(w.flags, "--standalone")
	}
	return w, nil
}

// opencodeProxyConfig builds a 4-wire native OpenCode v2 config so proxied sessions avoid cross-wire translation.
func opencodeProxyConfig(
	base string, wire route.Wire, model string, models []string, names map[string]string, effort route.Effort,
	permsJSON string,
) (string, error) {
	doc := vendorcfg.OpencodeMultiWireConfig(
		base, DispatchTokenEnv, vendorcfg.OpencodeProviderForWire(wire), model, effort, models,
	)
	vendorcfg.NameOpencodeModels(doc, names)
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

// hostOpencodeConfig adds the four proxy providers to a host server's inline config, keeping every key the host set.
func hostOpencodeConfig(parent, base string, models []string, names map[string]string) (string, error) {
	var doc map[string]any
	if strings.TrimSpace(parent) != "" {
		if err := json.Unmarshal([]byte(parent), &doc); err != nil {
			return "", fmt.Errorf("OPENCODE_CONFIG_CONTENT: %w", err)
		}
	}
	if doc == nil {
		doc = map[string]any{}
	}
	harness := vendorcfg.OpencodeNativeWireConfig(base, DispatchTokenEnv, models)
	vendorcfg.NameOpencodeModels(harness, names)
	for key, val := range harness {
		if _, set := doc[key]; !set {
			doc[key] = val
		}
	}
	own, okOwn := doc["providers"].(map[string]any)
	add, okAdd := harness["providers"].(map[string]any)
	if okOwn && okAdd {
		for name, p := range add {
			if _, set := own[name]; !set {
				own[name] = p
			}
		}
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
	if strings.TrimSpace(settingsJSON) == "" || HasFlag(passthrough, "--settings") {
		return flags
	}
	return append(flags, "--settings", settingsJSON)
}

// HasFlag reports whether args carry the flag name, alone or as name=value, before any "--" separator.
func HasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if len(a) >= len(name) && strings.HasPrefix(a, name) && (len(a) == len(name) || a[len(name)] == '=') {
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

func envLookup(env []string, key string) string {
	val := ""
	n := len(key)
	for _, kv := range env {
		if len(kv) > n && kv[n] == '=' && kv[:n] == key {
			val = kv[n+1:]
		}
	}
	return val
}
