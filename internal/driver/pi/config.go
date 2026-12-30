package pi

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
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
	return json.Marshal(poolDocJSON{Schema: poolModelsSchema, Providers: map[string]poolProviderJSON{providerName: prov}})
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
		if strings.HasSuffix(name, "_API_KEY") || strings.HasSuffix(name, "_AUTH_TOKEN") || strings.HasSuffix(name, "_TOKEN") {
			return name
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
	if codeModeBound(spec.Abilities) && customExt == "" {
		doc["codemode"] = map[string]any{"mode": "on"}
	}
	raw, _ := json.Marshal(doc)
	return append(raw, '\n')
}

// isolation is Pi's own lockdown: nothing discovered from the work dir or the user's home.
var isolation = []string{"--no-context-files", "--no-mcp", "--no-approve", "--no-extensions", "--no-skills",
	"--no-prompt-templates", "--no-themes"}

// codeModeBound reports whether a harness code_mode plan is among plans.
func codeModeBound(plans []subagents.AbilityPlan) bool {
	return slices.ContainsFunc(plans, harnessCodePlan)
}

func harnessCodePlan(p subagents.AbilityPlan) bool {
	return p.Ability == subagents.AbilityCodeMode && (p.Used == subagents.ViaHarness || p.Used == "")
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
	bound := codeModeBound(spec.Abilities)
	tools, constrained := effectiveColdTools(spec)
	switch {
	case bound && customExt != "":
		argv = append(argv, "-e", customExt)
		if spec.Tools && constrained && len(tools) == 0 {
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
	wire    route.Wire
	ids     []string
	facts   map[string]PoolModelFacts
	names   map[string]string
	rawJSON []byte
}

func sameModelFacts(a, b PoolModelFacts) bool {
	return a.Name == b.Name && a.Cost == b.Cost && a.Thinking == b.Thinking &&
		a.MinEffort == b.MinEffort && a.NoStore == b.NoStore && a.FixedEffort == b.FixedEffort &&
		a.ContextWindow == b.ContextWindow && a.MaxTokens == b.MaxTokens &&
		(a.Reasoning == b.Reasoning || (a.Reasoning != nil && b.Reasoning != nil && *a.Reasoning == *b.Reasoning)) &&
		slices.Equal(a.Input, b.Input)
}

func cachedPoolModelsJSON(cache *[]modelSliceCache, sp PoolProviderSpec) ([]byte, error) {
	factsPtr := reflect.ValueOf(sp.Facts).Pointer()
	namesPtr := reflect.ValueOf(sp.Names).Pointer()
	for _, c := range *cache {
		if c.wire != sp.Wire || len(c.ids) != len(sp.Models) || &c.ids[0] != &sp.Models[0] ||
			len(c.facts) != len(sp.Facts) || len(c.names) != len(sp.Names) {
			continue
		}
		if reflect.ValueOf(c.facts).Pointer() == factsPtr && reflect.ValueOf(c.names).Pointer() == namesPtr {
			return c.rawJSON, nil
		}
		match := true
		for _, id := range sp.Models {
			if !sameModelFacts(c.facts[id], sp.Facts[id]) || c.names[id] != sp.Names[id] {
				match = false
				break
			}
		}
		if match {
			return c.rawJSON, nil
		}
	}
	raw, err := encodePoolModelsArray(sp.Wire, sp.Models, sp.Facts, sp.Names)
	if err != nil {
		return nil, err
	}
	*cache = append(*cache, modelSliceCache{wire: sp.Wire, ids: sp.Models, facts: sp.Facts, names: sp.Names, rawJSON: raw})
	return raw, nil
}

type poolProviderRow struct {
	name      string
	baseURL   string
	api       string
	modelsRaw []byte
}

// BuildPoolModelsJSON builds a multi-provider models.json for warm Pi RPC workers.
func BuildPoolModelsJSON(keyEnv string, specs []PoolProviderSpec) ([]byte, error) {
	keyRef := apiKeyRef(keyEnv)
	cache := make([]modelSliceCache, 0, 8)
	rows := make([]poolProviderRow, 0, len(specs))
	byName := make(map[string]int, len(specs))
	for _, sp := range specs {
		api, ok := piAPI[sp.Wire]
		if !ok || sp.BaseURL == "" || len(sp.Models) == 0 {
			continue
		}
		modelsRaw, err := cachedPoolModelsJSON(&cache, sp)
		if err != nil {
			return nil, err
		}
		name := PoolProviderNameForSurface(sp.Wire, sp.Profile, sp.Surface)
		row := poolProviderRow{
			name:      name,
			baseURL:   normalizeEndpoint(sp.Wire, sp.BaseURL),
			api:       api,
			modelsRaw: modelsRaw,
		}
		if idx, exists := byName[name]; exists {
			rows[idx] = row
		} else {
			byName[name] = len(rows)
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil, errors.New("pi pool: no providers with models")
	}
	slices.SortFunc(rows, func(a, b poolProviderRow) int { return strings.Compare(a.name, b.name) })
	return marshalPoolDocRows(rows, keyRef), nil
}

func marshalPoolDocRows(rows []poolProviderRow, keyRef string) []byte {
	total := len(poolDocPrefix) + 2
	for _, r := range rows {
		total += len(r.name) + len(r.baseURL) + len(r.api) + len(keyRef) + len(r.modelsRaw) + 52
	}
	dst := make([]byte, 0, total)
	dst = append(dst, poolDocPrefix...)
	for i, r := range rows {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, r.name)
		dst = append(dst, `:{"baseUrl":`...)
		dst = appendJSONString(dst, r.baseURL)
		dst = append(dst, `,"api":`...)
		dst = appendJSONString(dst, r.api)
		dst = append(dst, `,"apiKey":`...)
		dst = appendJSONString(dst, keyRef)
		dst = append(dst, `,"models":`...)
		dst = append(dst, r.modelsRaw...)
		dst = append(dst, '}')
	}
	return append(dst, '}', '}')
}

const poolDocPrefix = `{"$schema":"` + poolModelsSchema + `","providers":{`

func encodePoolModelsArray(wire route.Wire, ids []string, facts map[string]PoolModelFacts, names map[string]string) ([]byte, error) {
	dst := make([]byte, 0, len(ids)*400+2)
	dst = append(dst, '[')
	for i, id := range ids {
		if i > 0 {
			dst = append(dst, ',')
		}
		f := facts[id]
		name := cmp.Or(names[id], f.Name, id)
		var err error
		if dst, err = appendPoolModelJSON(dst, wire, id, name, f); err != nil {
			return nil, err
		}
	}
	return append(dst, ']'), nil
}

func appendPoolModelJSON(dst []byte, wire route.Wire, id, name string, f PoolModelFacts) ([]byte, error) {
	dst = append(dst, `{"id":`...)
	dst = appendJSONString(dst, id)
	dst = append(dst, `,"type":"chat","name":`...)
	dst = appendJSONString(dst, name)
	if f.Reasoning == nil || *f.Reasoning {
		dst = append(dst, `,"reasoning":true,"input":[`...)
	} else {
		dst = append(dst, `,"reasoning":false,"input":[`...)
	}
	dst = appendJSONStrings(dst, poolInput(f.Input))
	dst = append(dst, `],"cost":{"input":`...)
	var err error
	if dst, err = appendJSONFloat(dst, f.Cost.Input); err != nil {
		return nil, err
	}
	dst = append(dst, `,"output":`...)
	if dst, err = appendJSONFloat(dst, f.Cost.Output); err != nil {
		return nil, err
	}
	dst = append(dst, `,"cacheRead":`...)
	if dst, err = appendJSONFloat(dst, f.Cost.CacheRead); err != nil {
		return nil, err
	}
	dst = append(dst, `,"cacheWrite":`...)
	if dst, err = appendJSONFloat(dst, f.Cost.CacheWrite); err != nil {
		return nil, err
	}
	dst = append(dst, `},"contextWindow":`...)
	dst = strconv.AppendInt(dst, int64(cmp.Or(f.ContextWindow, defaultPiContextWindow)), 10)
	dst = append(dst, `,"maxTokens":`...)
	dst = strconv.AppendInt(dst, int64(cmp.Or(f.MaxTokens, defaultPiMaxTokens)), 10)
	if compat := poolCompatJSONString(wire, f); compat != "" {
		dst = append(dst, `,"compat":`...)
		dst = append(dst, compat...)
	}
	if wire == route.WireResponses {
		if n := slices.Index(piLevels, string(f.MinEffort)); n > 0 {
			dst = append(dst, `,"thinkingLevelMap":`...)
			dst = append(dst, levelJSONCache[n]...)
		}
	}
	return append(dst, '}'), nil
}

func appendJSONStrings(dst []byte, items []string) []byte {
	for i, s := range items {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, s)
	}
	return dst
}

func appendJSONString(dst []byte, s string) []byte {
	for i := range len(s) {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			raw, _ := json.Marshal(s)
			return append(dst, raw...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"')
}

func appendJSONFloat(dst []byte, f float64) ([]byte, error) {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil, fmt.Errorf("json: unsupported value: %v", f)
	}
	if f == 0 {
		return append(dst, '0'), nil
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs < 1e-6 || abs >= 1e21 {
		fmtByte = 'e'
	}
	return strconv.AppendFloat(dst, f, fmtByte, -1, 64), nil
}

func poolCompatJSONString(wire route.Wire, f PoolModelFacts) string {
	switch wire {
	case route.WireAnthropic:
		if f.Thinking.Adaptive() {
			return `{"supportsEagerToolInputStreaming":false,"forceAdaptiveThinking":true,"supportsTemperature":false}`
		}
		return `{"supportsEagerToolInputStreaming":false,"forceAdaptiveThinking":false,"supportsTemperature":true}`
	case route.WireOpenAI:
		if f.NoStore {
			return `{"supportsStore":false,"supportsStrictMode":false}`
		}
		return `{"supportsStore":true,"supportsStrictMode":true}`
	case route.WireResponses:
		if f.FixedEffort {
			return `{"supportsMidConvoEffort":false}`
		}
		return `{"supportsMidConvoEffort":true}`
	}
	return ""
}

var levelJSONCache = func() [8]string {
	var out [8]string
	for n := 1; n <= len(piLevels); n++ {
		raw, _ := json.Marshal(levelCache[n])
		out[n] = string(raw)
	}
	return out
}()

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

var levelCache = func() [8]map[string]any {
	var out [8]map[string]any
	for n := 1; n <= len(piLevels); n++ {
		levels := make(map[string]any, n)
		for _, lvl := range piLevels[:n] {
			levels[lvl] = nil
		}
		out[n] = levels
	}
	return out
}()

// unsupportedLevels is the shared null-level map for the n lowest Pi levels; Pi clamps a null level upward.
func unsupportedLevels(n int) map[string]any { return levelCache[n] }
