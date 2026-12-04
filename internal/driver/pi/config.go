package pi

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

var _ = schemas.Register(schemas.Format{
	Name: "pi-config", Owner: "internal/driver/pi", Kind: schemas.Derived,
	Glob:    func() string { return filepath.Join(paths.StateDir(), "pi", "*", "runs", "*", "*.json") },
	Version: 1, Clean: "pi-runs",
})

// KeyRef is the apiKey value in every provider: Pi interpolates $NAME from its environment, so no token is on disk.
const KeyRef = "$HARNESS_PROXY_API_KEY"

// Bases are the proxy base URLs the caller resolved for the profile; an empty one means no route.
type Bases struct{ Claude, Responses, Chat, Gemini string }

type piProvider struct{ id, api, wire string }

var piProviders = []piProvider{
	{"dbx-claude", "anthropic-messages", providers.ProtocolAnthropic},
	{"dbx-gpt", "openai-responses", providers.ProtocolResponses},
	{"dbx-gemini", "google-generative-ai", providers.ProtocolGemini},
	{"dbx-chat", "openai-completions", providers.ProtocolOpenAI},
}

// classifierProvider is Pi's built-in provider whose decision model (jev-latest) codemode scripts classify with.
const classifierProvider = "typesafe"

func (b Bases) forWire(wire string) string {
	switch wire {
	case providers.ProtocolAnthropic:
		return b.Claude
	case providers.ProtocolResponses:
		return b.Responses
	case providers.ProtocolGemini:
		return b.Gemini
	}
	return b.Chat
}

// RunDirPrefix precedes the owning pid and random suffix, so `clean` can identify live runs.
const RunDirPrefix = "run-"

// RunsDir is the parent of every per-dispatch agent dir of profile; sessions live outside it, in pi/sessions.
func RunsDir(profile string) string {
	return filepath.Join(paths.StateDir(), "pi", profile, "runs")
}

// NewRunDir makes a private (0700) agent dir for one dispatch, so parallel dispatches never share a models.json.
func NewRunDir(profile string) (dir string, remove func(), err error) {
	root := RunsDir(profile)
	if err = os.MkdirAll(root, 0o700); err != nil {
		return "", nil, err
	}
	if dir, err = os.MkdirTemp(root, RunDirPrefix+strconv.Itoa(os.Getpid())+"-"); err != nil {
		return "", nil, err
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

// pickWire prefers native Claude, native Gemini, then Responses (except Grok, unstreamable on Databricks), else chat.
func pickWire(p *providers.Provider, wire string) (string, bool) {
	has := func(d string) bool { _, ok := p.Route(d); return ok }
	switch {
	case models.FamilyKind(wire) == models.FamilyClaude && has(providers.ProtocolAnthropic):
		return providers.ProtocolAnthropic, true
	case models.FamilyKind(wire) == models.FamilyGemini && has(providers.ProtocolGemini):
		return providers.ProtocolGemini, true
	case models.FamilyKind(wire) != models.FamilyClaude && !strings.HasPrefix(models.ModelKey(wire), "grok") &&
		providers.ResponsesServable(p, wire) && has(providers.ProtocolResponses):
		return providers.ProtocolResponses, true
	case models.ResponsesOnly(wire):
		return providers.ProtocolResponses, false
	}
	return providers.ProtocolOpenAI, has(providers.ProtocolOpenAI)
}

// compatFor is Pi's per-model compat; strict tools: Claude on anthropic only (dev, qa, prod accept, 2026-11-24).
func compatFor(wire, w string) map[string]any {
	c := map[string]any{}
	claude := models.FamilyKind(wire) == models.FamilyClaude
	if claude && !strings.Contains(wire, "haiku-4") {
		c["forceAdaptiveThinking"] = true
	}
	if claude && w == providers.ProtocolAnthropic {
		c["supportsStrictTools"] = true
	}
	if w == providers.ProtocolOpenAI && !models.IsOpenAIReasoning(wire) {
		c["maxTokensField"] = "max_tokens"
	}
	if len(c) == 0 {
		return nil
	}
	return c
}

// chatMaxTokens is the output limit for a chat-wire model with no known one: some serving endpoints cap output at 8192.
const chatMaxTokens = 8192

// chatCompat is the dbx-chat provider's compat: Databricks' chat route rejects the store parameter (HTTP 400).
var chatCompat = map[string]any{"supportsStore": false}

func modelEntry(p *providers.Provider, wire, label, w string) map[string]any {
	e := map[string]any{
		"id":   wire,
		"name": label,
		// Native Gemini supports thinkingConfig; Databricks rejects reasoning_effort on Gemini chat endpoints (HTTP 400).
		"reasoning": models.FamilyKind(wire) == models.FamilyClaude || models.IsOpenAIReasoning(wire) ||
			(models.FamilyKind(wire) == models.FamilyGemini && w == providers.ProtocolGemini),
	}
	e["contextWindow"] = providers.ContextTokens(p, wire, false)
	if l, ok := providers.LimitsFor(p, wire); ok && l.Output > 0 {
		e["maxTokens"] = l.Output
	} else if w == providers.ProtocolOpenAI {
		e["maxTokens"] = chatMaxTokens
	}
	if c := costFor(p, wire); c != nil {
		e["cost"] = c
	}
	return e
}

// costFor is Pi's per-model cost (USD per million tokens) from p's options.prices; nil when the model has no price.
func costFor(p *providers.Provider, wire string) map[string]any {
	key := models.ModelKey(wire)
	for id, pr := range p.Options.Prices {
		if models.ModelKey(id) == key {
			return map[string]any{"input": pr.Input, "output": pr.Output, "cacheRead": pr.CacheRead, "cacheWrite": pr.CacheWrite}
		}
	}
	return nil
}

type menuItem struct{ wire, label, w string }

// piMenu keeps BuildConfig and Runnable on the same reachable model set via catalog.View.
func piMenu(p, src *providers.Provider, bases Bases) (items []menuItem, dropped map[string][]string, err error) {
	entries, err := catalog.OpencodeMenuFor(src)
	dropped = map[string][]string{}
	raw := make([]catalog.ModelEntry, 0, len(entries))
	for _, m := range entries {
		raw = append(raw, catalog.ModelEntry{
			Provider: p.Provider, Profile: p.Name, Host: p.EndpointHost(),
			ModelID: agentconfig.MenuWire(p, m.ID), Name: m.Label,
			State: catalog.StateUnknown, Source: catalog.SourceStatic,
		})
	}
	view := catalog.View(raw, agentid.Pi, func(e catalog.ModelEntry) (string, string) {
		w, ok := pickWire(p, e.ModelID)
		if !ok {
			return "", "no pi wire"
		}
		return w, ""
	})
	for _, e := range view {
		if e.Wire == "" || bases.forWire(e.Wire) == "" {
			dropped[e.Wire] = append(dropped[e.Wire], e.Name)
			continue
		}
		items = append(items, menuItem{e.ModelID, e.Name, e.Wire})
	}
	return items, dropped, err
}

// Runnable reports whether model is on p's Pi menu, the one set BuildConfig writes; auto's pool admits only these.
func (piEngine) Runnable(p *providers.Provider, model string) bool {
	items, _, _ := piMenu(p, p, Bases{Claude: "x", Responses: "x", Chat: "x", Gemini: "x"})
	return slices.ContainsFunc(items, func(i menuItem) bool { return i.wire == model })
}

// ConfigOpts tunes per-run Pi settings emitted alongside models.json.
type ConfigOpts struct {
	ContextWindow int           // >0 overrides want's contextWindow (a typed [1m])
	Thinking      string        // native Pi thinking level for defaultThinkingLevel (empty = omit)
	IdleTimeout   time.Duration // >0 sets httpIdleTimeoutMs (aligned with harness idle limit)
	HasFallback   bool          // true caps Pi's own retries so harness failover hops fast
}

// Pi's built-in compaction defaults (docs/settings.md); overrides emit only when a model differs.
const (
	piDefaultReserveTokens    = 16384
	piDefaultKeepRecentTokens = 20000
)

// BuildConfig uses src's configured menu; a routed copy would miss saved picker additions.
func BuildConfig(p, src *providers.Provider, bases Bases, want string, opts ConfigOpts) (modelsJSON, settingsJSON []byte, menu map[string]string, err error) {
	if p == nil {
		return nil, nil, nil, errors.New("pi: no provider")
	}
	items, dropped, err := piMenu(p, src, bases)
	if err != nil {
		fmt.Fprintln(agentconfig.CatalogWarn, "pi:", err)
	}
	byWire := map[string][]map[string]any{}
	menu = map[string]string{}
	first := ""
	ids := map[string]string{}
	for _, pp := range piProviders {
		ids[pp.wire] = pp.id
	}
	for _, it := range items {
		e := modelEntry(p, it.wire, it.label, it.w)
		if it.wire == want && opts.ContextWindow > 0 {
			e["contextWindow"] = opts.ContextWindow
		}
		if c := compatFor(it.wire, it.w); c != nil {
			e["compat"] = c
		}
		byWire[it.w] = append(byWire[it.w], e)
		menu[it.wire] = ids[it.w]
		first = cmp.Or(first, it.wire)
	}
	for _, pp := range piProviders {
		if d := dropped[pp.wire]; len(d) > 0 {
			fmt.Fprintf(agentconfig.CatalogWarn, "pi: %s has no %s route; left out: %s\n", p.Name, pp.wire, strings.Join(d, ", "))
		}
	}
	// Use the requested model if on the menu, else the first entry, without relying on the sonnet alias.
	return render(p, bases, byWire, menu, cmp.Or(onMenu(menu, want), first), opts)
}

func onMenu(menu map[string]string, id string) string {
	if _, ok := menu[id]; ok {
		return id
	}
	return ""
}

func render(p *providers.Provider, bases Bases, byWire map[string][]map[string]any, menu map[string]string, def string, opts ConfigOpts) ([]byte, []byte, map[string]string, error) {
	out := map[string]any{}
	for _, pp := range piProviders {
		if len(byWire[pp.wire]) == 0 {
			continue
		}
		headers := maps.Clone(p.Headers)
		baseURL := bases.forWire(pp.wire)
		if pp.wire == providers.ProtocolGemini {
			// Pi's google-generative-ai sets apiVersion="" when baseUrl is set; include /v1beta for the proxy's gemini route.
			baseURL = strings.TrimRight(baseURL, "/") + "/v1beta"
		}
		prov := map[string]any{
			"baseUrl": baseURL, "api": pp.api, "apiKey": KeyRef, "headers": headers, "models": byWire[pp.wire],
		}
		if pp.wire == providers.ProtocolOpenAI {
			prov["compat"] = chatCompat
		}
		out[pp.id] = prov
	}
	if len(out) == 0 {
		return nil, nil, nil, fmt.Errorf("pi: provider %s has no model on a routed wire", p.Name)
	}
	if bases.Claude != "" { // Pi's built-in decision model then posts to the proxy's <base>/systemone (Jev, else Haiku)
		prov := map[string]any{"baseUrl": bases.Claude, "apiKey": KeyRef}
		if len(p.Headers) > 0 {
			prov["headers"] = maps.Clone(p.Headers)
		}
		out[classifierProvider] = prov
	}
	mj, err := json.MarshalIndent(map[string]any{"providers": out}, "", " ")
	if err != nil {
		return nil, nil, nil, err
	}
	sj, err := json.MarshalIndent(buildSettings(byWire, menu, def, opts), "", " ")
	if err != nil {
		return nil, nil, nil, err
	}
	return mj, sj, menu, nil
}

func buildSettings(byWire map[string][]map[string]any, menu map[string]string, def string, opts ConfigOpts) map[string]any {
	s := map[string]any{
		"defaultProvider":        menu[def],
		"defaultModel":           def,
		"packages":               []string{},
		"cacheWarming":           "off",
		"transport":              "sse",
		"defaultProjectTrust":    "never",
		"enableSkillCommands":    false,
		"enableInstallTelemetry": false,
		"retry":                  retrySettings(opts.HasFallback),
	}
	if opts.Thinking != "" {
		s["defaultThinkingLevel"] = opts.Thinking
	}
	if opts.IdleTimeout > 0 {
		s["httpIdleTimeoutMs"] = opts.IdleTimeout.Milliseconds()
	}
	if sh := defaultShellPath(); sh != "" {
		s["shellPath"] = sh
	}
	if overrides := compactionOverrides(byWire); len(overrides) > 0 {
		s["compaction"] = map[string]any{"enabled": true, "modelOverrides": overrides}
	}
	return s
}

func retrySettings(hasFallback bool) map[string]any {
	maxRetries, maxDelay := 3, 30000
	if hasFallback {
		maxRetries, maxDelay = 1, 10000
	}
	return map[string]any{
		"enabled":         true,
		"maxRetries":      maxRetries,
		"baseDelayMs":     2000,
		"maxAgentDelayMs": maxDelay,
		"provider":        map[string]any{"maxRetries": 0, "maxRetryDelayMs": maxDelay},
	}
}

func compactionOverrides(byWire map[string][]map[string]any) map[string]any {
	out := map[string]any{}
	for _, pp := range piProviders {
		for _, m := range byWire[pp.wire] {
			id, _ := m["id"].(string)
			win, _ := m["contextWindow"].(int)
			maxTok, _ := m["maxTokens"].(int)
			if ov := modelCompaction(win, maxTok); ov != nil {
				out[pp.id+"/"+id] = ov
			}
		}
	}
	return out
}

// modelCompaction reserves output headroom (capped at window/4) and clamps keepRecentTokens for small windows.
func modelCompaction(win, maxTok int) map[string]int {
	if win <= 0 {
		return nil
	}
	reserve := min(max(piDefaultReserveTokens, maxTok), win/4)
	keep := min(piDefaultKeepRecentTokens, max(win-reserve, 0)/3)
	if reserve == piDefaultReserveTokens && keep == piDefaultKeepRecentTokens {
		return nil
	}
	return map[string]int{"reserveTokens": reserve, "keepRecentTokens": keep}
}

var defaultShellPath = func() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	if _, err := os.Stat("/bin/bash"); err == nil {
		return "/bin/bash"
	}
	return ""
}

// WriteConfig writes models.json and settings.json into dir (0700) with 0600 files, leaving unchanged ones alone.
func WriteConfig(dir string, modelsJSON, settingsJSON []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, data := range map[string][]byte{"models.json": modelsJSON, "settings.json": settingsJSON} {
		if _, err := paths.WriteIfChanged(filepath.Join(dir, name), data, 0o600); err != nil {
			return fmt.Errorf("pi: write %s: %w", name, err)
		}
	}
	return nil
}
