package pi

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// providerName is the one provider models.json declares; the run has exactly one route.
const providerName = "run"

// noKey is the placeholder apiKey for an endpoint whose launch env carries no key variable.
const noKey = "none"

var piAPI = map[route.Wire]string{
	route.WireAnthropic: "anthropic-messages",
	route.WireOpenAI:    "openai-completions",
	route.WireResponses: "openai-responses",
	route.WireGemini:    "google-generative-ai",
}

// modelsJSON names the endpoint and the key variable by NAME; the key value never enters a file.
func modelsJSON(r route.Resolved, keyEnv string, facts PoolModelFacts) ([]byte, error) {
	api, ok := piAPI[r.Wire]
	if !ok {
		return nil, fmt.Errorf("pi: wire %q has no Pi api", r.Wire)
	}
	if r.Endpoint == "" {
		return nil, fmt.Errorf("pi: route %s has no endpoint", r.ID())
	}
	base := normalizeEndpoint(r.Wire, r.Endpoint)
	facts.ContextWindow = cmp.Or(r.ContextWindow, facts.ContextWindow)
	facts.MaxTokens = cmp.Or(r.MaxOutput, facts.MaxTokens)
	model := poolModel(r.Wire, string(r.Model), facts)
	model.Reasoning = r.Effort != ""
	prov := poolProviderJSON{BaseURL: base, API: api, APIKey: apiKeyRef(keyEnv), Models: []poolModelJSON{model}}
	return json.MarshalIndent(poolDocJSON{Schema: poolModelsSchema, Providers: map[string]poolProviderJSON{providerName: prov}}, "", " ")
}

// apiKeyRef records an environment variable's name, never its credential, in models.json.
func apiKeyRef(name string) string {
	if name == "" {
		return noKey
	}
	return "$" + name
}

// normalizeEndpoint strips duplicate wire segments and supplies Gemini's version when Pi does not.
func normalizeEndpoint(wire route.Wire, endpoint string) string {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	switch wire {
	case route.WireGemini:
		if !strings.HasSuffix(base, "/v1beta") && !strings.HasSuffix(base, "/v1") {
			base += "/v1beta"
		}
	case route.WireResponses:
		for strings.HasSuffix(base, "/responses") {
			base = strings.TrimSuffix(base, "/responses")
		}
	case route.WireOpenAI:
		for strings.HasSuffix(base, "/chat/completions") {
			base = strings.TrimSuffix(base, "/chat/completions")
		}
	case route.WireAnthropic:
		base = strings.TrimSuffix(base, "/v1/messages")
		base = strings.TrimSuffix(base, "/messages")
	}
	return base
}

// keyEnvName picks the credential variable's name from the launch env: the override, else the first key-like name.
func keyEnvName(override string, env []string) string {
	if override != "" {
		return override
	}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		for _, suf := range []string{"_API_KEY", "_AUTH_TOKEN", "_TOKEN"} {
			if strings.HasSuffix(name, suf) {
				return name
			}
		}
	}
	return ""
}

// writeRunDir makes the private agent directory holding this run's models.json and optional settings.json.
func writeRunDir(root string, models, settings []byte) (string, error) {
	dir, err := os.MkdirTemp(root, "pi-run-")
	if err != nil {
		return "", fmt.Errorf("pi: run dir: %w", err)
	}
	if err := fsx.WriteAtomicNoSync(filepath.Join(dir, "models.json"), models, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("pi: write models.json: %w", err)
	}
	if len(settings) > 0 {
		if err := fsx.WriteAtomicNoSync(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("pi: write settings.json: %w", err)
		}
	}
	return dir, nil
}

// silentWait is how long Pi waits on a quiet request: models reason unseen for minutes, and the dispatch has a limit.
const silentWait = 20 * time.Minute

// settingsJSON holds Pi's idle limit, and its built-in codemode when that ability runs without a custom extension.
func settingsJSON(spec subagents.LaunchSpec, customExt string) []byte {
	doc := map[string]any{"httpIdleTimeoutMs": silentWait.Milliseconds()}
	if code, bound := codeAbility(spec.Abilities); bound && customExt == "" {
		doc["codemode"] = map[string]any{"mode": codeModeName(code)}
	}
	raw, _ := json.Marshal(doc)
	return append(raw, '\n')
}

func codeModeName(code subagents.Ability) string {
	if code == subagents.AbilityCodeOnly {
		return "only"
	}
	return "on"
}

// isolation is Pi's own lockdown: nothing discovered from the work dir or the user's home.
var isolation = []string{"--no-context-files", "--no-mcp", "--no-approve", "--no-extensions", "--no-skills",
	"--no-prompt-templates", "--no-themes"}

// codeAbility returns the harness code-mode plan, if one is bound, as the strongest ask (code_only over code_mode).
func codeAbility(plans []subagents.AbilityPlan) (subagents.Ability, bool) {
	found, which := false, subagents.AbilityCodeMode
	for _, p := range plans {
		if !harnessCodePlan(p) {
			continue
		}
		found = true
		if p.Ability == subagents.AbilityCodeOnly {
			which = subagents.AbilityCodeOnly
		}
	}
	return which, found
}

func harnessCodePlan(p subagents.AbilityPlan) bool {
	return (p.Ability == subagents.AbilityCodeMode || p.Ability == subagents.AbilityCodeOnly) &&
		(p.Used == subagents.ViaHarness || p.Used == "")
}

// resolveAbilities marks each harness code-mode plan applied; Pi uses CodeModeExt when set, else builtin:codemode.
func resolveAbilities(plans []subagents.AbilityPlan, _ string) []subagents.AbilityPlan {
	out := make([]subagents.AbilityPlan, len(plans))
	for i, p := range plans {
		out[i] = p
		if harnessCodePlan(p) {
			out[i].Applied, out[i].Reason = true, ""
		}
	}
	return out
}

// newSessionID is a random UUID (version 4): Pi takes any id and keeps the session file under it.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("pi: session id: %w", err)
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// promptFor escapes slash commands and names the working directory for tool-enabled runs.
func promptFor(spec subagents.LaunchSpec) string {
	p := spec.Prompt
	if strings.HasPrefix(strings.TrimLeft(p, " \t"), "/") {
		p = "Task:\n" + p
	}
	if !spec.Tools || spec.Workdir == "" {
		return p
	}
	return p + "\n\nWorking directory: " + spec.Workdir +
		". Relative paths resolve against it; search inside it, never from the filesystem root."
}

// instructionArgs appends each existing file by path; Pi would take a missing path as literal prompt text.
func instructionArgs(files []string) []string {
	var argv []string
	for _, f := range files {
		if info, err := os.Stat(f); err == nil && info.Mode().IsRegular() {
			argv = append(argv, "--append-system-prompt", f)
		}
	}
	return argv
}

// inlineSystemMax is the largest SystemPrompt passed inline on argv; larger prompts ride a private temp file.
const inlineSystemMax = 4096

// writeSystemPromptFile writes long system prompts to dir/system.md so cold runs avoid large argv strings.
func writeSystemPromptFile(dir string, spec *subagents.LaunchSpec) error {
	if len(spec.SystemPrompt) <= inlineSystemMax {
		return nil
	}
	path := filepath.Join(dir, "system.md")
	if err := fsx.WriteAtomicNoSync(path, []byte(spec.SystemPrompt), 0o600); err != nil {
		return fmt.Errorf("pi: write system.md: %w", err)
	}
	spec.SystemPrompt = path
	return nil
}

func disallowsWrite(spec subagents.LaunchSpec) bool {
	return spec.ReadOnly || disallowsWriteTools(spec.DisallowedTools)
}

func disallowsWriteTools(disallowed []string) bool {
	for _, t := range disallowed {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "write", "edit", "multiedit", "notebookedit":
			return true
		}
	}
	return false
}

// buildArgv is the whole Pi command line; the prompt goes over RPC stdin, never argv.
func (d *Driver) buildArgv(spec subagents.LaunchSpec, handbackExt string) []string {
	argv := append([]string{"--mode", "rpc"}, isolation...)
	argv = append(argv, "--provider", providerName, "--model", string(spec.Route.Model))
	if spec.Route.Effort != "" {
		argv = append(argv, "--thinking", string(spec.Route.Effort))
	}
	if spec.SessionID != "" && d.opts.SessionDir != "" {
		argv = append(argv, "--session-dir", d.opts.SessionDir, "--session-id", spec.SessionID)
	} else {
		argv = append(argv, "--no-session")
	}
	if spec.SystemPrompt != "" {
		argv = append(argv, "--append-system-prompt", spec.SystemPrompt)
	}
	if spec.Tools {
		argv = append(argv, instructionArgs(d.opts.Instructions)...)
	}
	if handbackExt != "" {
		argv = append(argv, "-e", handbackExt)
	}
	return appendToolArgv(argv, spec, d.opts.CodeModeExt, handbackExt != "")
}

// appendToolArgv keeps extension tools enabled when disabling builtins, since --no-tools disables both.
func appendToolArgv(argv []string, spec subagents.LaunchSpec, customExt string, hasExt bool) []string {
	code, bound := codeAbility(spec.Abilities)
	tools, constrained := effectiveColdTools(spec)
	switch {
	case bound && customExt != "":
		argv = append(argv, "-e", customExt)
		if code == subagents.AbilityCodeOnly || (spec.Tools && constrained && len(tools) == 0) {
			return append(argv, "--no-builtin-tools")
		}
		if spec.Tools && constrained {
			return append(argv, "--tools", strings.Join(tools, ","))
		}
		return argv
	case bound && spec.Tools && constrained:
		argv = append(argv, "-e", "builtin:codemode")
		if len(tools) == 0 {
			return append(argv, "--tools", "codemode")
		}
		return append(argv, "--tools", strings.Join(append(tools, "codemode"), ","))
	case bound:
		return append(argv, "-e", "builtin:codemode", "--tools", "+codemode")
	case !spec.Tools, constrained && len(tools) == 0:
		if hasExt {
			return append(argv, "--no-builtin-tools")
		}
		return append(argv, "--no-tools")
	case constrained:
		return append(argv, "--tools", strings.Join(tools, ","))
	default:
		return argv
	}
}

func effectiveColdTools(spec subagents.LaunchSpec) ([]string, bool) {
	readOnly := disallowsWrite(spec)
	allowed, hasAllowed := piAllowedTools(spec.AllowedTools)
	if !hasAllowed {
		if readOnly {
			return []string{"read", "bash", "grep", "find", "ls"}, true
		}
		return nil, false
	}
	var out []string
	for _, t := range allowed {
		if t == "codemode" || (readOnly && (t == "write" || t == "edit")) {
			continue
		}
		out = append(out, t)
	}
	return out, true
}

type poolDocJSON struct {
	Schema    string                      `json:"$schema"`
	Providers map[string]poolProviderJSON `json:"providers"`
}

type poolProviderJSON struct {
	BaseURL string          `json:"baseUrl"`
	API     string          `json:"api"`
	APIKey  string          `json:"apiKey"`
	Models  []poolModelJSON `json:"models"`
}

type poolCompatJSON struct {
	SupportsEagerToolInputStreaming *bool `json:"supportsEagerToolInputStreaming,omitempty"`
	ForceAdaptiveThinking           *bool `json:"forceAdaptiveThinking,omitempty"`
	SupportsTemperature             *bool `json:"supportsTemperature,omitempty"`
	SupportsStore                   *bool `json:"supportsStore,omitempty"`
	SupportsStrictMode              *bool `json:"supportsStrictMode,omitempty"`
	SupportsMidConvoEffort          *bool `json:"supportsMidConvoEffort,omitempty"`
}

type poolModelJSON struct {
	ID               string          `json:"id"`
	Type             string          `json:"type"`
	Name             string          `json:"name"`
	Reasoning        bool            `json:"reasoning"`
	Input            []string        `json:"input"`
	Cost             PoolModelCost   `json:"cost"`
	ContextWindow    int             `json:"contextWindow"`
	MaxTokens        int             `json:"maxTokens"`
	Compat           *poolCompatJSON `json:"compat,omitempty"`
	ThinkingLevelMap map[string]any  `json:"thinkingLevelMap,omitempty"`
}

type modelSliceCache struct {
	wire  route.Wire
	ids   []string
	facts map[string]PoolModelFacts
	built []poolModelJSON
}

func sameModelFacts(a, b PoolModelFacts) bool {
	return a.Name == b.Name && a.Cost == b.Cost && a.Thinking == b.Thinking &&
		a.MinEffort == b.MinEffort && a.NoStore == b.NoStore && a.FixedEffort == b.FixedEffort &&
		a.ContextWindow == b.ContextWindow && a.MaxTokens == b.MaxTokens &&
		(a.Reasoning == b.Reasoning || (a.Reasoning != nil && b.Reasoning != nil && *a.Reasoning == *b.Reasoning)) &&
		slices.Equal(a.Input, b.Input)
}

func cachedPoolModels(cache *[]modelSliceCache, sp PoolProviderSpec) []poolModelJSON {
	for _, c := range *cache {
		if c.wire != sp.Wire || len(c.ids) != len(sp.Models) || &c.ids[0] != &sp.Models[0] || len(c.facts) != len(sp.Facts) {
			continue
		}
		match := true
		for _, id := range sp.Models {
			if !sameModelFacts(c.facts[id], sp.Facts[id]) {
				match = false
				break
			}
		}
		if match {
			return c.built
		}
	}
	built := make([]poolModelJSON, len(sp.Models))
	for i, id := range sp.Models {
		built[i] = poolModel(sp.Wire, id, sp.Facts[id])
	}
	*cache = append(*cache, modelSliceCache{wire: sp.Wire, ids: sp.Models, facts: sp.Facts, built: built})
	return built
}

// BuildPoolModelsJSON builds a multi-provider models.json for warm Pi RPC workers.
func BuildPoolModelsJSON(keyEnv string, specs []PoolProviderSpec) ([]byte, error) {
	providers := make(map[string]poolProviderJSON, len(specs))
	keyRef := apiKeyRef(keyEnv)
	cache := make([]modelSliceCache, 0, 8)
	for _, sp := range specs {
		api, ok := piAPI[sp.Wire]
		if !ok || sp.BaseURL == "" || len(sp.Models) == 0 {
			continue
		}
		providers[PoolProviderNameForSurface(sp.Wire, sp.Profile, sp.Surface)] = poolProviderJSON{
			BaseURL: normalizeEndpoint(sp.Wire, sp.BaseURL),
			API:     api,
			APIKey:  keyRef,
			Models:  cachedPoolModels(&cache, sp),
		}
	}
	if len(providers) == 0 {
		return nil, errors.New("pi pool: no providers with models")
	}
	return json.MarshalIndent(poolDocJSON{Schema: poolModelsSchema, Providers: providers}, "", " ")
}

// piLevels is Pi's thinking scale, lowest first; "off" is what the pool sets for a request without an effort.
var piLevels = []string{"off", string(route.EffortMinimal), string(route.EffortLow), string(route.EffortMedium),
	string(route.EffortHigh), string(route.EffortXHigh), "max"}

// poolModel is one models.json entry shaped by the model's catalog facts for the provider's wire.
func poolModel(wire route.Wire, id string, f PoolModelFacts) poolModelJSON {
	model := poolModelJSON{
		ID:            id,
		Type:          "chat",
		Name:          cmp.Or(f.Name, id),
		Reasoning:     f.Reasoning == nil || *f.Reasoning,
		Input:         poolInput(f.Input),
		Cost:          f.Cost,
		ContextWindow: cmp.Or(f.ContextWindow, defaultPiContextWindow),
		MaxTokens:     cmp.Or(f.MaxTokens, defaultPiMaxTokens),
		Compat:        poolCompat(wire, f),
	}
	if n := slices.Index(piLevels, string(f.MinEffort)); wire == route.WireResponses && n > 0 {
		model.ThinkingLevelMap = unsupportedLevels(n)
	}
	return model
}

var (
	flagTrue, flagFalse     = true, false
	compatAnthropicAdaptive = poolCompatJSON{
		SupportsEagerToolInputStreaming: &flagFalse,
		ForceAdaptiveThinking:           &flagTrue,
		SupportsTemperature:             &flagFalse,
	}
	compatAnthropicFixed = poolCompatJSON{
		SupportsEagerToolInputStreaming: &flagFalse,
		ForceAdaptiveThinking:           &flagFalse,
		SupportsTemperature:             &flagTrue,
	}
	compatOpenAIStore   = poolCompatJSON{SupportsStore: &flagTrue, SupportsStrictMode: &flagTrue}
	compatOpenAINoStore = poolCompatJSON{SupportsStore: &flagFalse, SupportsStrictMode: &flagFalse}
	compatRespDynamic   = poolCompatJSON{SupportsMidConvoEffort: &flagTrue}
	compatRespFixed     = poolCompatJSON{SupportsMidConvoEffort: &flagFalse}
)

// poolCompat is the explicit per-wire compat block, or nil for a wire with no Pi compat switches.
func poolCompat(wire route.Wire, f PoolModelFacts) *poolCompatJSON {
	switch wire {
	case route.WireAnthropic:
		if f.Thinking.Adaptive() {
			return &compatAnthropicAdaptive
		}
		return &compatAnthropicFixed
	case route.WireOpenAI:
		if f.NoStore {
			return &compatOpenAINoStore
		}
		return &compatOpenAIStore
	case route.WireResponses:
		if f.FixedEffort {
			return &compatRespFixed
		}
		return &compatRespDynamic
	}
	return nil
}

var defaultPoolInput = []string{"text"}

// poolInput returns the model's input kinds; the result is only marshaled and must not be mutated.
func poolInput(in []string) []string {
	if len(in) == 0 {
		return defaultPoolInput
	}
	return in
}

var (
	levelMu    sync.Mutex
	levelCache [8]map[string]any
)

// unsupportedLevels is the shared null-level map for the n lowest Pi levels; Pi clamps a null level upward.
func unsupportedLevels(n int) map[string]any {
	levelMu.Lock()
	defer levelMu.Unlock()
	if levelCache[n] == nil {
		levels := make(map[string]any, n)
		for _, lvl := range piLevels[:n] {
			levels[lvl] = nil
		}
		levelCache[n] = levels
	}
	return levelCache[n]
}
