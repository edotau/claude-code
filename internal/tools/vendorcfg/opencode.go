package vendorcfg

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

// NewOpencode maps opencode.json(c) model, provider options and mcp; permission round-trips through Extra.
func NewOpencode() Codec {
	return treeCodec{
		name:    "opencode",
		format:  FormatJSONC,
		managed: []string{"model", "provider", "mcp"},
		decode:  opencodeDecode,
		encode:  opencodeEncode,
	}
}

// opencodeServers is the mcp object: local {command: [cmd, args...], environment} or remote {url}, plus enabled.
var opencodeServers = serverShape{decode: opencodeServerDecode, encode: opencodeServerEncode}

func opencodeDecode(tree map[string]any) (Config, []loss.Loss) {
	cfg := Config{MCPServers: decodeServers(obj(tree, "mcp"), opencodeServers)}
	provider, model, found := strings.Cut(str(tree, "model"), "/")
	if found {
		cfg.Provider, cfg.Model = route.ProviderID(provider), route.ModelID(model)
	} else {
		cfg.Model = route.ModelID(provider)
	}
	if opts := lookupObject(tree, opencodeOptions(cfg.Provider)); cfg.Provider != "" && opts != nil {
		cfg.BaseURL = str(opts, "baseURL")
		cfg.APIKeyEnv = envReference(str(opts, "apiKey"))
	}
	return cfg, nil
}

// opencodeOptions is the path of one provider's options object.
func opencodeOptions(p route.ProviderID) []string {
	return []string{"provider", string(p), "options"}
}

// envReference returns VAR from opencode's "{env:VAR}"; a literal key is never carried.
func envReference(s string) string {
	if name, ok := strings.CutPrefix(s, "{env:"); ok {
		return strings.TrimSuffix(name, "}")
	}
	return ""
}

func opencodeEncode(tree map[string]any, cur, next Config) []loss.Loss {
	if cur.Model != next.Model || cur.Provider != next.Provider {
		model := string(next.Model)
		if next.Provider != "" && model != "" {
			model = string(next.Provider) + "/" + model
		}
		putKey(tree, "model", model)
	}
	items := opencodeProvider(tree, cur, next)
	if !equalish(cur.MCPServers, next.MCPServers) {
		items = append(items, putServers(tree, []string{"mcp"}, next.MCPServers, opencodeServers)...)
	}
	items = append(items, dropHooks(next, "opencode hooks are plugins, not config keys")...)
	return append(items, dropUnsupported(next,
		note{"effort", "opencode sets reasoning effort per model, not globally"},
		note{"plans_directory", "opencode has no plans directory setting"},
		note{"env", "opencode.json has no env block"},
		note{"features", "opencode.json has no feature table"},
	)...)
}

// opencodeProvider updates baseURL and apiKey in the named provider's options, leaving other providers alone.
func opencodeProvider(tree map[string]any, cur, next Config) []loss.Loss {
	if sameEndpoint(cur, next) {
		return nil
	}
	if next.Provider == "" {
		return dropUnsupported(next,
			note{"base_url", "opencode keys the endpoint by provider, which is not set"},
			note{"api_key_env", "opencode keys the token by provider, which is not set"},
		)
	}
	path := opencodeOptions(next.Provider)
	prev := lookupObject(tree, path)
	key := keyValue(prev, "apiKey", envReference, "{env:%s}", next.APIKeyEnv)
	putPath(tree, path, merged(prev, map[string]any{"baseURL": orNil(next.BaseURL), "apiKey": key}))
	return nil
}

func opencodeServerDecode(name string, m map[string]any) MCPServer {
	s := MCPServer{
		Name:    name,
		URL:     str(m, "url"),
		Headers: NormalizeStringMap(stringMap(m["headers"])),
		Env:     NormalizeStringMap(stringMap(m["environment"])),
	}
	if argv := stringList(m["command"]); len(argv) > 0 {
		s.Command, s.Args = argv[0], NormalizeStringSlice(argv[1:])
	}
	switch str(m, "type") {
	case "local":
		s.Transport = transportStdio
	case "remote":
		s.Transport = transportHTTP
	default:
		s.Transport = inferTransport(s.Command, s.URL)
	}
	if len(s.Args) == 0 {
		s.Args = nil
	}
	if enabled, ok := m["enabled"].(bool); ok && !enabled {
		s.Disabled = true
	}
	return s
}

func opencodeServerEncode(prev map[string]any, s MCPServer) (map[string]any, []loss.Loss) {
	var enabled any
	if s.Disabled {
		enabled = false
	}
	fields := map[string]any{
		"enabled":     enabled,
		"url":         orNil(FormatPlaceholders(s.URL, "{env:%s}")),
		"headers":     anyMap(FormatStringMap(s.Headers, "{env:%s}")),
		"environment": anyMap(FormatStringMap(s.Env, "{env:%s}")),
		"command":     nil,
	}
	var items []loss.Loss
	if s.Command != "" {
		fields["type"] = "local"
		argv := append([]string{s.Command}, FormatStringSlice(s.Args, "{env:%s}")...)
		fields["command"] = anyList(argv)
	} else {
		fields["type"] = "remote"
	}
	if s.Cwd != "" {
		items = append(items, serverLoss(s, "cwd", loss.Dropped, "opencode mcp entries carry no cwd"))
	}
	if s.Transport == transportSSE {
		items = append(items, serverLoss(s, "transport", loss.Degraded, "opencode remote servers negotiate the transport"))
	}
	return merged(prev, fields), items
}

// OpencodeRoute is one routed endpoint: Provider id, Base URL, KeyEnv bearer variable name, Model, Models, Effort.
type OpencodeRoute struct {
	Provider string
	Base     string
	KeyEnv   string
	Model    string
	Models   []string
	Effort   route.Effort
}

// Wire-native OpenCode v2 provider IDs; WireOpenAI keeps "claude-code" for config compatibility.
const (
	OpencodeProviderAnthropic = "claude-code-anthropic"
	OpencodeProviderOpenAI    = "claude-code"
	OpencodeProviderResponses = "claude-code-responses"
	OpencodeProviderGemini    = "claude-code-gemini"
)

// OpencodeProviderForWire returns the OpenCode v2 provider ID speaking wire natively through the loopback proxy.
func OpencodeProviderForWire(w route.Wire) string {
	switch w {
	case route.WireAnthropic:
		return OpencodeProviderAnthropic
	case route.WireResponses:
		return OpencodeProviderResponses
	case route.WireGemini:
		return OpencodeProviderGemini
	default:
		return OpencodeProviderOpenAI
	}
}

// OpencodeDefaultFormatter returns an empty object enabling OpenCode's built-in formatters while keeping overrides.
func OpencodeDefaultFormatter() map[string]any {
	return map[string]any{}
}

// OpencodeMultiWireConfig builds an OpenCode v2 config registering all four wire-native loopback proxy providers.
func OpencodeMultiWireConfig(
	proxyBase, keyEnv, defaultProvider, defaultModel string, effort route.Effort, models []string,
) map[string]any {
	root := stripOpencodeWireSuffix(proxyBase)
	modelMap := map[string]any{}
	for _, id := range append(slices.Clone(models), defaultModel) {
		if id != "" {
			modelMap[id] = OpencodeModel(id)
		}
	}
	mk := func(id, pkg, suffix string) map[string]any {
		return map[string]any{
			"name":     id,
			"package":  pkg,
			"env":      []string{keyEnv},
			"settings": map[string]any{"baseURL": root + suffix},
			"models":   modelMap,
		}
	}
	doc := map[string]any{
		"$schema":   "https://opencode.ai/config.json",
		"formatter": OpencodeDefaultFormatter(),
		"providers": map[string]any{
			OpencodeProviderAnthropic: mk(OpencodeProviderAnthropic, "@opencode/ai/providers/anthropic-compatible", "/v1"),
			OpencodeProviderOpenAI:    mk(OpencodeProviderOpenAI, "@opencode/ai/providers/openai-compatible", "/v1"),
			OpencodeProviderResponses: mk(OpencodeProviderResponses, "@opencode/ai/providers/openai-compatible-responses", "/codex/v1"),
			OpencodeProviderGemini:    mk(OpencodeProviderGemini, "@opencode/ai/providers/google", "/v1beta"),
		},
	}
	if defaultModel == "" {
		return doc
	}
	ref := cmp.Or(defaultProvider, OpencodeProviderOpenAI) + "/" + defaultModel
	doc["model"] = ref
	if effort != "" {
		withEffort := map[string]any{"model": ref + "#" + string(effort)}
		doc["agents"] = map[string]any{"build": withEffort, "plan": withEffort}
	}
	return doc
}

// OpencodeNativeWireConfig assigns each model only to its single native loopback wire provider.
func OpencodeNativeWireConfig(proxyBase, keyEnv string, models []string) map[string]any {
	root := stripOpencodeWireSuffix(proxyBase)
	byProv := map[string]map[string]any{}
	for _, id := range models {
		if id == "" {
			continue
		}
		prov := opencodeProviderForModel(id)
		if byProv[prov] == nil {
			byProv[prov] = map[string]any{}
		}
		byProv[prov][id] = OpencodeModel(id)
	}
	specs := []struct{ id, pkg, suffix string }{
		{OpencodeProviderAnthropic, "@opencode/ai/providers/anthropic-compatible", "/v1"},
		{OpencodeProviderOpenAI, "@opencode/ai/providers/openai-compatible", "/v1"},
		{OpencodeProviderResponses, "@opencode/ai/providers/openai-compatible-responses", "/codex/v1"},
		{OpencodeProviderGemini, "@opencode/ai/providers/google", "/v1beta"},
	}
	providers := map[string]any{}
	for _, s := range specs {
		if len(byProv[s.id]) == 0 {
			continue
		}
		providers[s.id] = map[string]any{
			"name":     s.id,
			"package":  s.pkg,
			"env":      []string{keyEnv},
			"settings": map[string]any{"baseURL": root + s.suffix},
			"models":   byProv[s.id],
		}
	}
	return map[string]any{
		"$schema":   "https://opencode.ai/config.json",
		"formatter": OpencodeDefaultFormatter(),
		"providers": providers,
	}
}

func opencodeProviderForModel(id string) string {
	switch {
	case strings.HasPrefix(id, "claude-"):
		return OpencodeProviderAnthropic
	case strings.HasPrefix(id, "gemini-"):
		return OpencodeProviderGemini
	case strings.HasPrefix(id, "gpt-"), strings.HasPrefix(id, "grok-"):
		return OpencodeProviderResponses
	default:
		return OpencodeProviderOpenAI
	}
}

func stripOpencodeWireSuffix(base string) string {
	root := strings.TrimRight(strings.TrimSpace(base), "/")
	for _, suffix := range []string{"/codex/v1", "/v1beta", "/v1"} {
		if trimmed, ok := strings.CutSuffix(root, suffix); ok {
			return trimmed
		}
	}
	return root
}

// OpencodeRouteConfig builds the inline config for a routed endpoint in OpenCode's native (V2) provider dialect.
func OpencodeRouteConfig(r OpencodeRoute) map[string]any {
	models := map[string]any{}
	for _, id := range append(slices.Clone(r.Models), r.Model) {
		if id != "" {
			models[id] = OpencodeModel(id)
		}
	}
	doc := map[string]any{
		"$schema":   "https://opencode.ai/config.json",
		"formatter": OpencodeDefaultFormatter(),
		"providers": map[string]any{r.Provider: map[string]any{
			"name":     r.Provider,
			"package":  "@opencode/ai/providers/openai-compatible",
			"env":      []string{r.KeyEnv},
			"settings": map[string]any{"baseURL": r.Base},
			"models":   models,
		}},
	}
	if r.Model == "" {
		return doc
	}
	ref := r.Provider + "/" + r.Model
	doc["model"] = ref
	if r.Effort != "" {
		withEffort := map[string]any{"model": ref + "#" + string(r.Effort)}
		doc["agents"] = map[string]any{"build": withEffort, "plan": withEffort}
	}
	return doc
}

// SpliceOpencodeProxyProvider splices a secret-free V2 loopback provider into opencode.jsonc in place.
func SpliceOpencodeProxyProvider(have []byte, r OpencodeRoute) ([]byte, error) {
	r.Provider = strings.TrimSpace(r.Provider)
	r.Base = strings.TrimSpace(r.Base)
	r.KeyEnv = strings.TrimSpace(r.KeyEnv)
	r.Model = strings.TrimSpace(r.Model)
	if r.Provider == "" || r.Base == "" || r.KeyEnv == "" {
		return nil, errors.New("opencode proxy config requires non-empty provider, base and key_env")
	}
	doc := bytes.TrimPrefix(slices.Clone(have), []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(StripJSONC(doc))) == 0 {
		doc = []byte("{}\n")
	}
	models := map[string]any{}
	for _, id := range append(slices.Clone(r.Models), r.Model) {
		if id != "" {
			models[id] = OpencodeModel(id)
		}
	}
	entry := map[string]any{
		"name":     r.Provider,
		"package":  "@opencode/ai/providers/openai-compatible",
		"env":      []string{r.KeyEnv},
		"settings": map[string]any{"baseURL": strings.TrimRight(r.Base, "/")},
		"models":   models,
	}
	want, err := SpliceJSON(doc, []string{"providers", r.Provider}, entry)
	if err != nil {
		return nil, err
	}
	if r.Model != "" {
		want, err = SpliceJSON(want, []string{"model"}, r.Provider+"/"+r.Model)
	}
	return want, err
}

// NameOpencodeModels sets the picker name of every provider's model listed in names; other models keep their id.
func NameOpencodeModels(doc map[string]any, names map[string]string) {
	providers, _ := doc["providers"].(map[string]any)
	for _, p := range providers {
		prov, _ := p.(map[string]any)
		models, _ := prov["models"].(map[string]any)
		for id, m := range models {
			if entry, ok := m.(map[string]any); ok && names[id] != "" {
				entry["name"] = names[id]
			}
		}
	}
}

// OpencodeModel is one model entry: its effort variants plus the catalog's context and output limits when known.
func OpencodeModel(id string) map[string]any {
	entry := map[string]any{"variants": OpencodeVariants()}
	limit := map[string]any{}
	if n := models.DefaultContextWindow(id); n > 0 {
		limit["context"] = n
	}
	if n := models.DefaultMaxOutput(id); n > 0 {
		limit["output"] = n
	}
	if len(limit) > 0 {
		entry["limit"] = limit
	}
	return entry
}

// OpencodeVariants lists one variant per harness effort level, selected as provider/model#<effort>.
func OpencodeVariants() []map[string]any {
	efforts := []route.Effort{route.EffortMinimal, route.EffortLow, route.EffortMedium, route.EffortHigh, route.EffortXHigh}
	out := make([]map[string]any, 0, len(efforts))
	for _, e := range efforts {
		out = append(out, map[string]any{"id": string(e), "settings": map[string]any{"reasoningEffort": string(e)}})
	}
	return out
}

// CoreRuleFiles returns the absolute paths of the rules/manifest.json `tier: core` rule files, highest priority first.
func CoreRuleFiles(manifestJSON []byte, root string) []string {
	var manifest struct {
		Overrides map[string]struct {
			Tier     string `json:"tier"`
			Priority int    `json:"priority"`
			Skip     bool   `json:"skip"`
		} `json:"overrides"`
	}
	if json.Unmarshal(manifestJSON, &manifest) != nil {
		return nil
	}
	var rels []string
	for rel, ov := range manifest.Overrides {
		if ov.Tier == "core" && !ov.Skip && strings.HasPrefix(rel, "rules/") {
			rels = append(rels, rel)
		}
	}
	slices.SortFunc(rels, func(a, b string) int {
		if d := manifest.Overrides[b].Priority - manifest.Overrides[a].Priority; d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	out := make([]string, 0, len(rels))
	for _, rel := range rels {
		out = append(out, filepath.Join(root, filepath.FromSlash(rel)))
	}
	return out
}

// MergeOpencodeInstructions keeps user entries and replaces current or stale worktree core rule paths with files.
func MergeOpencodeInstructions(have, files []string, root, home string) []string {
	tilde := func(p string) string {
		if rel, err := filepath.Rel(home, p); err == nil && home != "" && !strings.HasPrefix(rel, "..") {
			return "~/" + filepath.ToSlash(rel)
		}
		return p
	}
	rulesDir := tilde(filepath.Join(root, "rules")) + "/"
	suffixes := make([]string, 0, len(files))
	for _, f := range files {
		suffixes = append(suffixes, "/rules/"+filepath.Base(f))
	}
	var out []string
	for _, entry := range have {
		norm := tilde(entry)
		if strings.HasPrefix(norm, rulesDir) || isStaleHarnessRule(norm, home, suffixes) {
			continue
		}
		if !slices.Contains(out, entry) {
			out = append(out, entry)
		}
	}
	for _, f := range files {
		if p := tilde(f); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func isStaleHarnessRule(entry, home string, suffixes []string) bool {
	matched := false
	for _, suf := range suffixes {
		if strings.HasSuffix(entry, suf) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	if strings.Contains(entry, "/worktrees/") || strings.Contains(entry, "/.claude/rules/") {
		return true
	}
	expanded := entry
	if rest, ok := strings.CutPrefix(entry, "~/"); ok && home != "" {
		expanded = filepath.Join(home, filepath.FromSlash(rest))
	}
	_, err := os.Stat(expanded)
	return err != nil
}

// MapClaudeToOpencodeCLI maps settings.json UI keys and the harness theme onto OpenCode's cli.json keys.
func MapClaudeToOpencodeCLI(claudeSettingsJSON, themeJSON []byte) map[string]any {
	out := map[string]any{}
	var themeDoc map[string]any
	if json.Unmarshal(themeJSON, &themeDoc) == nil && themeDoc["theme"] != nil {
		out["theme"] = themeDoc["theme"]
	}
	src, err := decodeClaudeSettings(claudeSettingsJSON)
	if err != nil {
		return out
	}
	env := stringMap(src["env"])
	if copilotTruthyEnv(env["CLAUDE_CODE_DISABLE_TERMINAL_TITLE"]) {
		out["terminal"] = map[string]any{"title": false}
	}
	if boolTrue(src["prefersReducedMotion"]) {
		out["animations"] = false
	}
	if speed, err := strconv.ParseFloat(env["CLAUDE_CODE_SCROLL_SPEED"], 64); err == nil && speed > 0 {
		out["scroll"] = map[string]any{"speed": speed}
	}
	if boolTrue(src["inputNeededNotifEnabled"]) {
		out["attention"] = map[string]any{"notifications": true}
	}
	return out
}

// opencodeBuiltinAgents are the agent ids OpenCode ships; a harness file with one of these ids would shadow it.
var opencodeBuiltinAgents = []string{"build", "plan", "explore", "general", "compaction", "summary", "title"}

// OpencodeBuiltinAgent reports whether name, compared without case, is an agent id OpenCode ships itself.
func OpencodeBuiltinAgent(name string) bool {
	return slices.Contains(opencodeBuiltinAgents, strings.ToLower(strings.TrimSpace(name)))
}

// OpencodeCLIUnset returns the keys, or members one level down, of mapped that cliJSON leaves unset; theme is one unit.
func OpencodeCLIUnset(mapped map[string]any, cliJSON []byte) map[string]any {
	var set map[string]any
	_ = json.Unmarshal(StripJSONC(cliJSON), &set)
	out := map[string]any{}
	for key, value := range mapped {
		have, present := set[key]
		sub, isObj := value.(map[string]any)
		haveObj, haveIsObj := have.(map[string]any)
		if !isObj || key == "theme" || (present && !haveIsObj) {
			if !present {
				out[key] = value
			}
			continue
		}
		missing := map[string]any{}
		for name, v := range sub {
			if _, ok := haveObj[name]; !ok {
				missing[name] = v
			}
		}
		if len(missing) > 0 {
			out[key] = missing
		}
	}
	return out
}
